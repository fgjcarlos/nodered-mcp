// Package mcp wires up the Model Context Protocol server.
//
// It is a thin layer: the heavy lifting is done by the nodered.Client,
// this package just adapts the client's methods into the three MCP
// primitives — tools, resources, prompts.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"golang.org/x/time/rate"

	"github.com/fgjcarlos/nodered-mcp/internal/config"
	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
	"github.com/fgjcarlos/nodered-mcp/internal/oauth"
)

// Server bundles the MCP server and the Node-RED client it talks to.
//
// The registries below record what was actually registered, which is what the
// startup log reports. They are per-Server, not package-level: read-only and
// full servers can coexist in one process and must not see each other's tools.
type Server struct {
	mcpServer *server.MCPServer
	nrClient  *nodered.Client
	// version is what the server reports during the MCP handshake
	// (carried through NewMCPServer's name+version arguments). Stored
	// here so handlers — get_runtime_info in particular — can include
	// it in their JSON output without re-deriving from build flags.
	version string
	// opts preserves the knobs that have to survive New() and surface again
	// later (runHTTP needs HTTPMaxBody to wrap the mux). Storing the whole
	// struct avoids a long argument list that has to grow with every knob.
	opts Options
	// readOnly withholds every tool that mutates the Node-RED instance.
	readOnly bool
	// debugStream remembers whether the operator opted in to opening the
	// /comms WebSocket. When false, debugTail stays nil and
	// startDebugTail is a no-op. The field is stored on the Server so a
	// future code path can report it without poking into debugTail.
	debugStream bool
	// debugTail streams debug output in the background. Nil when the tail
	// could not be constructed, in which case get_debug_messages says so
	// rather than the server refusing to start.
	debugTail *nodered.DebugTail
	// statusTail mirrors debugTail for node-status events on the same
	// /comms WebSocket (issue #51). Nil when the tail could not be
	// constructed, in which case get_node_status reports a clear
	// "stream unavailable" message. The tail lives independently of
	// debugTail because debug and status have different lifetimes
	// (consume-and-forget vs remember-the-latest), but they share the
	// MCP_DEBUG_STREAM opt-in for the same reason: the /comms dial can
	// crash the runtime on some Node-RED versions.
	statusTail *nodered.StatusTail

	// Serialize temporary context helper deployment, dispatch and cleanup
	// with all writes from this MCP server, including backup restores.
	ctxHelperMu helperMutex

	// denylist reports whether a given node type is forbidden by the
	// operator-configured MCP_NODE_DENYLIST. Issue #81: defaults to a
	// closure that allows every type when nil (no denylist configured).
	// Stored as a closure so tests can swap in any predicate.
	denylist func(string) bool

	// listFlowsFullThreshold is the node-count limit for list_flows
	// detail="full", get_flow and the nodered://flows/current resource,
	// which has no force and fails instead (issue #510). If the total node count exceeds this value and the
	// caller has not passed force=true, the handler returns a warning
	// instead of the full payload (issue #111).
	listFlowsFullThreshold int

	tools     []mcp.Tool
	resources []mcp.Resource
	prompts   []mcp.Prompt
}

// Options configures a Server. It exists so the constructor signature
// can grow with new knobs without churning every test call site. A zero
// Options gives the dev-friendly defaults the MCP server has always
// shipped with (no denylist — issue #81's defaults are applied at the
// config layer, not here, so tests can opt out explicitly).
type Options struct {
	// Version is what the server reports during the MCP handshake.
	// Callers pass the build-time version (see main.version) so the
	// binary and the server identity stay in sync.
	Version string
	// ReadOnly withholds every tool that mutates the Node-RED instance.
	ReadOnly bool
	// DebugStream opts in to opening the /comms WebSocket tail at
	// server start. See MCP_DEBUG_STREAM / --debug-stream docs.
	DebugStream bool
	// NodeDenylist is the set of node types the write tools must
	// refuse to deploy. Empty slice (or nil) means "no denylist":
	// every node type is allowed. See config.Load for the
	// operator-facing toggle MCP_NODE_DENYLIST (issue #81).
	NodeDenylist []string
	// HTTPMaxBody caps the size of a single HTTP request body, in
	// bytes. Zero is treated as the 32 MiB default by runHTTP. The
	// bound is enforced at the mux via http.MaxBytesHandler so a
	// hostile client cannot stream an unbounded payload over one
	// connection (issue #86).
	HTTPMaxBody int
	// AllowInsecureLoopback silences the startup warning emitted when
	// the HTTP transport comes up on a loopback bind with no token
	// and no OAuth verifier (issue #89). It does NOT change any auth
	// decision: the pass-through middleware is still installed and
	// config.validate still requires a token on non-loopback binds.
	// Operators who intentionally deploy behind a reverse proxy with
	// upstream auth (mTLS at the proxy, IP allowlist, etc.) can set
	// this to true to acknowledge the loopback-without-token trade-
	// off and stop the nag on every restart.
	AllowInsecureLoopback bool
	// HTTPRatePerSec is the steady-state per-source-IP request rate
	// the HTTP transport allows (req/s). Zero falls back to
	// defaultHTTPRatePerSec. See internal/mcp/http_ratelimit.go for
	// the middleware that enforces it (issue #90).
	HTTPRatePerSec float64
	// HTTPRateBurst is the per-source-IP burst size. Zero falls back to
	// defaultHTTPRateBurst (issue #90).
	HTTPRateBurst int
	// HTTPRateDisabled opts out of the rate limiter entirely. When
	// true, runHTTP installs a pass-through middleware in place of the
	// limiter. Off by default — the limiter is the safe choice.
	HTTPRateDisabled bool
	// ListFlowsFullThreshold is the maximum node count that
	// list_flows detail="full" and get_flow return without an explicit
	// force=true override, and that the flows resource returns. Zero is treated as the default (200). Issue #111.
	ListFlowsFullThreshold int
}

// defaultHTTPMaxBody is the fallback for the per-request body cap when
// the operator does not set HTTPMaxBody. 32 MiB fits the largest
// legitimate MCP request (set_flows on a sizable flow set) while making
// a memory-exhaustion attack expensive.
const defaultHTTPMaxBody = 32 << 20

// defaultHTTPRatePerSec is the steady-state per-source-IP request rate
// the HTTP transport allows when the operator does not set
// HTTPRatePerSec. 1 req/s is tight enough to make brute-force expensive
// and loose enough that a legit agent loop is unaffected (issue #90).
const defaultHTTPRatePerSec = 1.0

// defaultHTTPRateBurst is the per-source-IP bucket size when the
// operator does not set HTTPRateBurst. A burst of 10 covers a typical
// agent loop (initialize + a few tool calls in flight) without making
// brute-force cheap (issue #90).
const defaultHTTPRateBurst = 10

// buildDenylist turns a slice of node types into a closure the write
// tools can call per-node. The closure form lets tests inject any
// predicate they like (the slice path is reserved for production). A
// nil or empty slice yields a pass-through closure: empty denylist is
// the documented opt-out, not a regression.
//
// The closure reports whether a type is DENIED. The client consumes the
// same predicate through nodered.NodePolicy, which reports the opposite
// (whether a type is ALLOWED), so the two are bridged where the policy
// is installed.
func buildDenylist(types []string) func(string) bool {
	if len(types) == 0 {
		return func(string) bool { return false }
	}
	set := make(map[string]struct{}, len(types))
	for _, t := range types {
		set[strings.ToLower(strings.TrimSpace(t))] = struct{}{}
	}
	return func(t string) bool {
		_, ok := set[strings.ToLower(strings.TrimSpace(t))]
		return ok
	}
}

// New builds a fully-configured MCP server. It registers all tools,
// resources and prompts declared in the rest of this package.
//
// When readOnly is set, only side-effect-free tools are registered: the
// mutating ones are never advertised to the client, so a model cannot call
// what it cannot see. Resources and prompts are read-only surfaces and are
// always registered.
//
// When debugStream is false, the WebSocket tail to /comms is not started
// at all — neither constructed nor registered with the server. This is the
// default and the safe one: starting a /comms dial on some Node-RED
// versions (notably :latest) crashes the runtime via a bug in
// @node-red/editor-api/auth/tokens.js. Operators who need debug streaming
// opt in explicitly via MCP_DEBUG_STREAM=true.
//
// opts.NodeDenylist is wired into the server's denylist closure. The
// write tools call it before forwarding any node payload to Node-RED
// (issue #81 — defense in depth against RCE via the "exec" / "system"
// node types). Empty slice (or nil) means "no denylist": every node type
// is allowed. See config.Load for the operator-facing toggle
// MCP_NODE_DENYLIST.
func New(nrClient *nodered.Client, opts Options) *Server {
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	instructions := ""
	if !opts.ReadOnly {
		instructions = backupRecoveryNotice
	}
	s := server.NewMCPServer(
		"nodered-mcp",
		version,
		server.WithInstructions(instructions),
		server.WithToolCapabilities(false),
		server.WithResourceCapabilities(false, false),
		server.WithPromptCapabilities(false),
	)

	srv := &Server{
		mcpServer:   s,
		version:     version,
		nrClient:    nrClient,
		opts:        opts,
		readOnly:    opts.ReadOnly,
		debugStream: opts.DebugStream,
		denylist:    buildDenylist(opts.NodeDenylist),
	}

	// Issue #329: the policy is enforced by the client, on the effective
	// configuration each write would deploy. The client is the only layer
	// that knows the final node after a patch is merged, and the only one
	// that sees a whole document with nested subflow definitions. The
	// server keeps the deny-list closure for the checks that must be
	// reported before a request is built.
	nrClient.SetNodePolicy(func(nodeType string) bool {
		return !srv.denylist(nodeType)
	})

	// Issue #111: apply the threshold, falling back to 200 when zero.
	if opts.ListFlowsFullThreshold > 0 {
		srv.listFlowsFullThreshold = opts.ListFlowsFullThreshold
	} else {
		srv.listFlowsFullThreshold = 200
	}

	// The debug tail is best-effort and opt-in. A Node-RED that is
	// unreachable, or one that crashes on the /comms handshake (Node-RED
	// :latest as of writing), must not stop the other 23 tools from working
	// and must not bring the runtime down by triggering the upstream bug.
	if !opts.DebugStream {
		// Issue #159: surface this hint at Warn level so it is visible
		// under the defensive MCP_LOG_LEVEL=warn production default,
		// not only at the noisier Info level.
		slog.Warn("debug stream disabled; set MCP_DEBUG_STREAM=true to enable")
	} else {
		if tail, err := nodered.NewDebugTail(nrClient, nodered.DefaultDebugBufferSize); err != nil {
			slog.Warn("debug tail unavailable", "error", err)
		} else {
			srv.debugTail = tail
		}
		// The status tail shares the same /comms transport and the
		// same opt-in. A failure to construct it (typically: the
		// base URL has an unparseable scheme) is logged but does
		// not stop the rest of the server.
		if tail, err := nodered.NewStatusTail(nrClient); err != nil {
			slog.Warn("status tail unavailable", "error", err)
		} else {
			srv.statusTail = tail
		}
	}

	srv.registerTools()
	srv.registerResources()
	srv.registerPrompts()

	// Probe the Node-RED version asynchronously so the boot path is
	// not blocked by a slow or unreachable runtime.
	//
	// Issue #340: the probe used to be skipped for any loopback URL,
	// which also skipped the shipped default (http://localhost:1880)
	// — a real local Node-RED. The fixture case is now an explicit
	// option on the client (nodered.Options.SkipVersionProbe), so a
	// mock that must not see GET /settings opts out instead of being
	// recognised by its address.
	go func() {
		probeCtx, cancel := context.WithTimeout(context.Background(), versionProbeTimeout)
		defer cancel()
		v := srv.nrClient.NodeRedVersion(probeCtx)
		if !v.Known {
			slog.Warn("could not detect Node-RED version; tools may fail with version-gated errors")
			return
		}
		degraded := degradedTools(v, srv.tools)
		slog.Info("Node-RED version detected",
			"node_red_version", v.String(),
			"degraded_tools", degraded,
		)
	}()

	slog.Info("MCP server initialized",
		"tools", len(srv.tools),
		"resources", len(srv.resources),
		"prompts", len(srv.prompts),
		"read_only", opts.ReadOnly,
	)

	return srv
}

// degradedTools counts how many registered tools the running
// Node-RED version cannot serve. Pure function — the gate table
// (#170) is the single source of truth and the tools slice is the
// registered set, so adding a new minimum is one map entry plus
// one registerTools call.
//
// Only counts tools whose gate is a minimum NR version; runtime-
// state and debug-stream gates are not banners-worthy because
// they are operator-controlled settings, not runtime facts.
func degradedTools(nrVersion nodered.Version, tools []mcp.Tool) int {
	if !nrVersion.Known {
		return 0
	}
	degraded := 0
	for _, t := range tools {
		min, ok := MinVersionForKnown(t.Name)
		if !ok {
			continue
		}
		if !nrVersion.AtLeast(min.Major, min.Minor, min.Patch) {
			degraded++
		}
	}
	return degraded
}

// addReadTool registers a side-effect-free tool with bounded transport retries.
func (s *Server) addReadTool(tool mcp.Tool, handler server.ToolHandlerFunc) {
	// mcp-go defaults every tool to destructive; clients use these hints to
	// decide what needs approval. Write tools keep the conservative default.
	tool.Annotations.ReadOnlyHint = mcp.ToBoolPtr(true)
	tool.Annotations.DestructiveHint = mcp.ToBoolPtr(false)
	tool.Annotations.IdempotentHint = mcp.ToBoolPtr(true)
	s.attachMinVersion(&tool)
	s.mcpServer.AddTool(tool, s.withTimeoutRetry(tool.Name, handler))
	s.tools = append(s.tools, tool)
}

// addWriteTool registers a tool that mutates the Node-RED instance — its
// persisted config, its palette, or its running flows. Skipped entirely in
// read-only mode. Writes get one bounded attempt, never an automatic replay.
func (s *Server) addWriteTool(tool mcp.Tool, handler server.ToolHandlerFunc) {
	if s.readOnly {
		return
	}
	s.attachMinVersion(&tool)
	// Configuration writes must not replace/delete a verified helper between
	// discovery and dispatch. set_context and restore_backup already hold this
	// mutex in their handlers; every other write uses the same lock ordering.
	if tool.Name != "set_context" && tool.Name != "restore_backup" {
		write := handler
		handler = func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if err := s.ctxHelperMu.LockContext(ctx); err != nil {
				return mcp.NewToolResultError("waiting for context helper lock: " + err.Error() + "; no action was started"), nil
			}
			defer s.ctxHelperMu.Unlock()
			return write(ctx, req)
		}
	}
	s.mcpServer.AddTool(tool, s.withTimeoutAttempts(tool.Name, handler, 1))
	s.tools = append(s.tools, tool)
}

// attachMinVersion appends the Node-RED version requirement to the
// tool description, if the table has an entry for this tool. This is
// the single point that consults nodered_min_version_for at
// registration time — registerTools does not need to know which
// tools have a minimum, and a future tool only needs one map entry.
//
// Annotating here (not at construction) keeps the existing
// `mcp.NewTool("name", mcp.WithDescription(...), ...)` calls readable;
// the audit that motivated this found the prior annotation buried in
// hand-edited prose on three different tools.
func (s *Server) attachMinVersion(tool *mcp.Tool) {
	ann := MinVersionAnnotation(tool.Name)
	if ann == "" {
		return
	}
	tool.Description = tool.Description + ann
}

// toolTimeout is the default per-tool call deadline. Set per the v0.5.12
// audit: the audit observed 4-minute hangs; 15s is well below that and above
// the largest legitimate write that has no budget of its own.
//
// It is a var so a test can scale it down; production never reassigns it.
var toolTimeout = 15 * time.Second

// toolBudgetHeadroom is the slack the wrapper adds to a budget the client
// also asks for.
//
// The deadline this wrapper sets is the *parent* of the client's, and a
// child context cannot extend its parent. With equal deadlines the
// wrapper's fires first and the client's own budget never binds: the
// client would ask for five minutes and get the wrapper's five minutes,
// counted from before the call was even queued. The headroom lets the
// client's budget govern the runtime work while the wrapper still bounds
// the whole call.
//
// A call that waits longer than the headroom for the write lock still
// spends that wait out of its runtime budget. A runtime budget fully
// independent of the queue would remove the wrapper's bound on the call,
// and with it the bound on how long a write holds the lock.
const toolBudgetHeadroom = 30 * time.Second

// toolBudgets gives the tools whose work legitimately outlasts the default
// deadline their own budget, plus the headroom that keeps the client's
// budget the binding one. The client asks for the same budget
// (nodered.InstallTimeout, nodered.SettingsStateTimeout), and the deadline
// this wrapper sets is the *parent* of the client's: a child context cannot
// extend its parent, so a 15s wrapper silently truncated a 5-minute npm
// install and reported an indeterminate outcome (issue #339).
//
// It is a var so a test can scale it down; production never reassigns it.
// TestIssue339BudgetKeysAreRegisteredTools keeps the keys honest: a renamed
// tool would fall back to the default without anyone noticing.
var toolBudgets = map[string]time.Duration{
	"install_node":    nodered.InstallTimeout + toolBudgetHeadroom,
	"uninstall_node":  nodered.InstallTimeout + toolBudgetHeadroom,
	"set_flows":       nodered.SettingsStateTimeout + toolBudgetHeadroom,
	"set_flows_state": nodered.SettingsStateTimeout + toolBudgetHeadroom,
	"restore_backup":  nodered.SettingsStateTimeout + toolBudgetHeadroom,
}

// toolBudget returns the deadline one attempt of toolName gets.
func toolBudget(toolName string) time.Duration {
	if d, ok := toolBudgets[toolName]; ok {
		return d
	}
	return toolTimeout
}

// maxRetries is the number of additional read attempts after the first call.
// Each attempt has its own budget (45s total with no outer deadline for a
// tool on the default budget).
const maxRetries = 2

// withTimeoutRetry is reserved for side-effect-free read tools.
func (s *Server) withTimeoutRetry(toolName string, handler server.ToolHandlerFunc) server.ToolHandlerFunc {
	return s.withTimeoutAttempts(toolName, handler, maxRetries+1)
}

// withTimeoutAttempts bounds each attempt. A failed write exchange is not
// evidence that the runtime did nothing, so single-attempt tools report an
// indeterminate outcome rather than replaying the handler.
func (s *Server) withTimeoutAttempts(toolName string, handler server.ToolHandlerFunc, attempts int) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for attempt := 1; ; attempt++ {
			callCtx, cancel := context.WithTimeout(ctx, toolBudget(toolName))
			res, err := handler(callCtx, req)
			cancel()
			if !isTransportError(err) {
				return res, err
			}
			if attempts == 1 {
				return mcp.NewToolResultError(fmt.Sprintf("tool %q outcome is indeterminate: %v. The action may already have executed; inspect the Node-RED runtime before repeating the operation.", toolName, err)), nil
			}
			if attempt == attempts || ctx.Err() != nil {
				return nil, fmt.Errorf("tool %q failed after %d attempts: %w", toolName, attempt, err)
			}
			slog.Warn("tool call retried after transport error", "tool", toolName, "attempt", attempt, "error", err)
		}
	}
}

// isTransportError uses types, never operator-facing text, to classify failures.
func isTransportError(err error) bool {
	var apiErr *nodered.APIError
	if errors.As(err, &apiErr) {
		return false
	}
	// A write that gave up waiting for the write lock did nothing at all
	// (issue #347): it is not evidence of a partial action, so it is not an
	// indeterminate outcome. The refusal wraps the context error, so it has
	// to be recognized before the context errors below.
	var refused *nodered.WriteLockRefusedError
	if errors.As(err, &refused) {
		return false
	}
	var transportErr *nodered.TransportError
	var netErr *net.OpError
	return errors.As(err, &transportErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.As(err, &netErr)
}

// toolTransportError preserves both the displayed handler context and the
// underlying error chain until the registration wrapper applies its policy.
type toolTransportError struct {
	message string
	cause   error
}

func (e *toolTransportError) Error() string { return e.message }
func (e *toolTransportError) Unwrap() error { return e.cause }

// toolResultError preserves transport identity without serializing it into the
// MCP result. Validation and HTTP API errors keep their existing result shape.
//
// A node-type policy refusal is rendered with the canonical operator-facing
// message, whichever handler produced it: the policy is enforced by the
// client (see nodered.SetNodePolicy), so the refusal can surface from any
// write path and the operator must see the same wording everywhere.
func toolResultError(err error, message string) (*mcp.CallToolResult, error) {
	if nodeType, denied := deniedNodeType(err); denied {
		return mcp.NewToolResultError(deniedNodeMessage(nodeType)), nil
	}
	if res, refused := flowGuardResult(err); refused {
		return res, nil
	}
	res := mcp.NewToolResultError(message)
	if isTransportError(err) {
		return res, &toolTransportError{message: message, cause: err}
	}
	return res, nil
}

// resultFirstText returns the first text content, if any.
func resultFirstText(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return ""
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		return ""
	}
	return tc.Text
}

// startDebugTail begins streaming debug output in the background. It is
// deliberately started with the server rather than on first use: the point of
// a tail is to already hold what happened before you thought to ask.
//
// The tail is opt-in via MCP_DEBUG_STREAM. When that flag is off,
// debugTail is nil and Run is never started — opening the WebSocket on
// some Node-RED versions (notably :latest as of writing) crashes the
// runtime via @node-red/editor-api/auth/tokens.js.
//
// Since issue #51 the same call also starts the status tail: it
// reuses the same /comms socket and the same opt-in (the upstream
// bug applies to any /comms consumer, not just the debug one).
func (s *Server) startDebugTail(ctx context.Context) {
	if !s.debugStream {
		return
	}
	if s.debugTail != nil {
		go s.debugTail.Run(ctx)
	}
	if s.statusTail != nil {
		go s.statusTail.Run(ctx)
	}
}

// debugStreamObservation reports what the MCP observed of the debug
// tail. A nil tail means no /comms endpoint could be derived from the
// configured Node-RED URL (issue #341).
func (s *Server) debugStreamObservation() StreamObservation {
	if s.debugTail == nil {
		return StreamObservation{State: StreamStateUnavailable}
	}
	connected, everConnected, lastErr := s.debugTail.State()
	return observeTail(connected, everConnected, lastErr)
}

// statusStreamObservation mirrors debugStreamObservation for the status
// tail.
func (s *Server) statusStreamObservation() StreamObservation {
	if s.statusTail == nil {
		return StreamObservation{State: StreamStateUnavailable}
	}
	connected, everConnected, lastErr := s.statusTail.State()
	return observeTail(connected, everConnected, lastErr)
}

// Run starts the server over stdio and blocks until the client
// disconnects or an error occurs.
func (s *Server) Run() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.startDebugTail(ctx)

	slog.Info("starting MCP server (stdio transport)")
	return server.ServeStdio(s.mcpServer)
}

// RunHTTP starts the server over the streamable-HTTP transport and blocks
// until the process receives SIGINT/SIGTERM or the listener fails. The MCP
// endpoint is served at <addr>/mcp. On signal it shuts down gracefully.
//
// auth selects the authentication mode:
//   - token != "": require a static Bearer matching token (config.validate
//     decides whether that is mandatory for the bind address).
//   - verifier != nil: require a JWT Bearer, verified against the pinned
//     issuer and audience, signed by a key in verifier's keyset.
//
// Exactly one is required UNLESS addr is loopback-only, in which case
// config.validate already cleared the "no auth on a public bind" rule and
// the server can come up without credentials. config.validate is the single
// gate that decides whether the listen address is reachable from outside —
// RunHTTP trusts it and never re-decides.
func (s *Server) RunHTTP(addr, token string, verifier *oauth.Verifier) error {
	// signal.NotifyContext makes shutdown "send SIGINT/SIGTERM" the
	// production contract. Tests inject a cancelable context instead
	// so the smoke can drive Shutdown() programmatically.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return s.runHTTP(ctx, addr, token, verifier)
}

// runHTTP is the testable inner loop: real http.Server, real mcp-go,
// real timeout configuration. The handler chain itself lives in
// buildHTTPHandler so tests can drive the same chain via httptest
// without binding a TCP port.
func (s *Server) runHTTP(ctx context.Context, addr, token string, verifier *oauth.Verifier) error {
	// Timeouts: ReadHeaderTimeout closes the Slowloris window. ReadTimeout
	// and IdleTimeout cap stuck connections. WriteTimeout is deliberately
	// left at zero because mcp-go's Streamable HTTP transport serves
	// long-lived SSE responses (text/event-stream via http.Flusher); a
	// global WriteTimeout would kill the SSE stream before it has a chance
	// to deliver. Tightening WriteTimeout would require a second http.Server
	// with its own mux around the SSE path; that's a larger refactor and
	// out of scope here.
	//
	// ponytail: WriteTimeout=0 is the intentional ceiling for SSE; a
	// per-handler deadline is the upgrade path if a future tool ever
	// produces runaway writes.
	httpServer := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// mcp-go answers 403 to a foreign Host on a loopback connection, to stop
	// DNS rebinding: a web page that points its own domain at 127.0.0.1 and
	// drives the server from the victim's browser. A reverse proxy on this
	// machine that keeps the public Host looks the same (issue #508). With a
	// token or OAuth the check adds nothing, because the browser never
	// attaches those credentials by itself. Without them it is the only
	// guard, so it stays on, also with AllowInsecureLoopback.
	authenticated := token != "" || verifier != nil
	mcpHTTP := server.NewStreamableHTTPServer(s.mcpServer,
		server.WithStreamableHTTPServer(httpServer),
		server.WithDisableLocalhostProtection(authenticated))

	handler, err := s.buildHTTPHandler(addr, token, verifier, mcpHTTP)
	if err != nil {
		return err
	}
	httpServer.Handler = handler

	s.startDebugTail(ctx)

	errCh := make(chan error, 1)
	go func() { errCh <- mcpHTTP.Start(addr) }()

	slog.Info("starting MCP server (http transport)",
		"addr", addr, "endpoint", "/mcp",
		"auth_mode", authModeLabel(token, verifier))
	if token == "" && verifier == nil {
		// Issue #89: loopback-without-token is the configuration a
		// reverse-proxy deployment silently lands on. The bind is on
		// 127.0.0.1, so this branch is "safe" by the loopback rule —
		// but the proxy is what makes the port reachable from the
		// network, so any client that can reach the proxy can call
		// any tool with no credentials. Surface that explicitly so
		// the operator has a chance to notice before a deploy. The
		// AllowInsecureLoopback opt-out is for operators who have
		// upstream auth (mTLS at the proxy, IP allowlist, etc.) and
		// do not want the nag on every restart; it does not change
		// any auth decision.
		if s.opts.AllowInsecureLoopback {
			slog.Warn("http transport has no authentication on loopback (operator-acknowledged)",
				"addr", addr,
				"acknowledged_via", "AllowInsecureLoopback=true",
				"risk", "anyone able to reach this address — including a reverse proxy forwarding to 127.0.0.1 — can call any tool without credentials",
				"mitigation", "ensure upstream auth (mTLS at the proxy, IP allowlist, or another layer) covers every path to the listener",
			)
		} else {
			slog.Warn("http transport has no authentication; loopback bind assumed safe",
				"addr", addr,
				"risk", "this assumes no reverse proxy (nginx/Caddy/Traefik) is forwarding external traffic to this address; a proxy makes 127.0.0.1 reachable from the network and bypasses auth for every client that can reach the proxy",
				"mitigation", "set MCP_HTTP_TOKEN (or configure MCP_OAUTH_ISSUER + MCP_OAUTH_AUDIENCE) for real auth, or set MCP_ALLOW_INSECURE_LOOPBACK=1 to acknowledge upstream-only auth and silence this warning",
			)
		}
	}
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutdown signal received, stopping http server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return mcpHTTP.Shutdown(shutdownCtx)
	}
}

// runHTTP is the testable inner loop. It owns the server lifecycle but
// not the shutdown signal — that decision lives in RunHTTP, where the
// signal handling is also documented. The split keeps the smoke test
// honest (real http.Server, real mcp-go, real timeout configuration)
// without giving up the operator-facing signal contract.
func (s *Server) buildHTTPHandler(addr, token string, verifier *oauth.Verifier, mcpHandler http.Handler) (http.Handler, error) {
	// Build the full handler chain (auth -> mux -> body cap -> rate limit)
	// so it is the same when bound to a real TCP listener or driven via
	// httptest in tests. No IO happens here. mcpHandler is the mcp-go
	// streamable HTTP wrapper constructed by runHTTP (and by tests); passing
	// it in avoids coupling buildHTTPHandler to that particular mcp-go API.

	var authMW func(http.Handler) http.Handler
	switch {
	case token != "":
		authMW = func(next http.Handler) http.Handler { return requireBearer(token, next) }
	case verifier != nil:
		authMW = func(next http.Handler) http.Handler { return oauth.RequireOAuth(verifier, next) }
	case config.IsLoopbackAddr(addr):
		// Loopback bind: no auth, but the mux must still be reached --
		// use a pass-through middleware rather than nil so the
		// handler below can wrap unconditionally.
		//
		// SECURITY (issue #89): the loopback check assumes the listen
		// address is reachable only from this host. A common
		// deployment is "nginx / Caddy / Traefik reverse-proxying
		// 127.0.0.1:8090" — every connection the proxy accepts
		// arrives on 127.0.0.1, so this branch silently bypasses auth
		// for anyone who can reach the proxy. The startup warning
		// emitted in runHTTP calls out the trap; the
		// AllowInsecureLoopback option lets operators who know they
		// have upstream auth (mTLS at the proxy, IP allowlist, etc.)
		// silence the nag without weakening any guard.
		authMW = func(next http.Handler) http.Handler { return next }
	default:
		// config.validate should have caught this. Fail loudly rather
		// than come up without authentication.
		return nil, errors.New("mcp: RunHTTP called without token or OAuth verifier")
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", logRequests(recoverPanics(authMW(mcpHandler))))

	// Issue #86: cap the body of every HTTP request. Without this a single
	// hostile client can stream an unbounded payload over one connection
	// and exhaust memory. We use a two-layer guard rather than the stdlib's
	// MaxBytesHandler alone:
	//
	//   1. If Content-Length is set above the cap, reject with 413
	//      immediately. This is the fast path for an attacker who announces
	//      a giant payload and saves the bandwidth.
	//   2. Otherwise wrap the body with http.MaxBytesReader so a chunked-
	//      encoded body that grows past the cap is also rejected.
	//
	// MaxBytesHandler is the stdlib's recommended idiom but in Go 1.18+ it
	// only wraps the body — the response code depends on what the inner
	// handler writes when its read fails, and mcp-go's transport maps that
	// to a generic 400 PARSE_ERROR. Pre-checking Content-Length gives us a
	// clean 413 for the common case while keeping MaxBytesReader as the
	// safety net for chunked bodies.
	maxBody := s.opts.HTTPMaxBody
	if maxBody <= 0 {
		maxBody = defaultHTTPMaxBody
	}

	// Issue #90: per-source-IP token-bucket rate limit. Applied AFTER
	// the body cap (so the cheap size check still fires first) but
	// BEFORE auth (so an attacker brute-forcing a bearer or hammering
	// an unauthenticated loopback bind is throttled). When the
	// operator opts out via HTTPRateDisabled (env
	// MCP_HTTP_RATE_DISABLED=true), we install a pass-through
	// middleware so the rest of the wiring does not have to branch.
	rateMW := func(next http.Handler) http.Handler { return next }
	if !s.opts.HTTPRateDisabled {
		perSec := s.opts.HTTPRatePerSec
		if perSec <= 0 {
			perSec = defaultHTTPRatePerSec
		}
		burst := s.opts.HTTPRateBurst
		if burst <= 0 {
			burst = defaultHTTPRateBurst
		}
		limiter := newPerIPLimiter(rate.Limit(perSec), burst)
		rateMW = func(next http.Handler) http.Handler { return rateLimitByIP(limiter, next) }
	}
	return maxBodyHandler(int64(maxBody), rateMW(mux)), nil
}

// authModeLabel returns "bearer" or "oauth" for the startup log line so
// operators can see at a glance which mode the server booted with.
func authModeLabel(token string, verifier *oauth.Verifier) string {
	if token != "" {
		return "bearer"
	}
	if verifier != nil {
		return "oauth"
	}
	return "none"
}

// maxBodyHandler wraps next so a request whose body exceeds maxN bytes
// is rejected with 413 (Request Entity Too Large). The check is two-
// layered:
//
//  1. If Content-Length is set above the cap, reject immediately
//     without reading the body. This is the fast path for an attacker
//     who announces a giant payload.
//  2. Otherwise wrap the body with http.MaxBytesReader so a chunked-
//     encoded body that grows past the cap is rejected at read time
//     rather than silently buffered.
//
// The function exists because http.MaxBytesHandler (the stdlib's
// recommended idiom) only wraps the body in Go 1.18+; the response
// code then depends on what the inner handler does on read error, and
// mcp-go's streamable HTTP transport maps that to a 400 PARSE_ERROR —
// a generic "client messed up" rather than the "body too large" the
// operator (and the issue #86 spec) want to see in their logs.
func maxBodyHandler(maxN int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxN {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxN)
		next.ServeHTTP(w, r)
	})
}
