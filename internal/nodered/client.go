package nodered

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fgjcarlos/nodered-mcp/internal/lock"
)

// Client talks to a Node-RED instance via its admin HTTP API.
//
// It is safe for concurrent use: each call uses its own request and the
// underlying *http.Client is concurrency-safe.
type Client struct {
	baseURL       string
	httpClient    *http.Client
	staticToken   string
	passwordAuth  *passwordAuth
	backupDir     string
	backupKeep    int
	backupMu      sync.Mutex
	sessionBackup string
	// insecure is retained because the /comms WebSocket dials separately from
	// httpClient and needs the same TLS decision.
	insecure bool
	// registryClient talks to the npm registry (search_nodes). It is kept
	// separate from httpClient so the NODERED_INSECURE flag, which disables
	// TLS verification for a local Node-RED with a self-signed cert, does NOT
	// silently disable verification on the public registry — that would be a
	// MITM hole on the install path. registryClient always verifies TLS.
	registryClient *http.Client
	searchBaseURL  string
	// writeMu serializes the mutating endpoints (POST /flows, PUT /flow/:id,
	// DELETE /flow/:id, POST /flows/state, the palette mutations).
	// Multiple tools/call requests on the same MCP session were racing:
	// each handler read the flow, mutated its in-memory copy, and wrote it
	// back; the last writer won and earlier mutations were silently lost.
	// ponytail: global lock, per-flow locks if throughput matters.
	//
	// The wait is cancelable (issue #347): a caller whose context is
	// canceled or whose deadline passes gives up instead of staying parked
	// on the lock until the current holder finishes.
	writeMu lock.CtxMutex

	// nrVersion caches the Node-RED version probe (see version.go).
	// The probe runs at most once per Client while it succeeds, and
	// is retried after a bounded interval when it fails.
	nrVersion versionCache

	// skipVersionProbe disables the Node-RED version probe entirely.
	// It is the explicit "this is a test fixture" switch that
	// replaced the old loopback-URL heuristic (issue #340): a real
	// local Node-RED on http://localhost:1880 must still be probed.
	skipVersionProbe bool

	// policy is the node-type policy consulted before any write is
	// deployed (see policy.go). A nil policy allows every node type.
	// Set once at construction time by the MCP layer, which owns the
	// operator-facing policy.
	policy               NodePolicy
	registeredTypesCache registeredTypeCache
	// registeredTypesTTL bounds how long a palette snapshot is trusted before
	// it is refetched (see registered_types.go). Tests override it; there is
	// deliberately no CLI flag or env var for it.
	registeredTypesTTL time.Duration
	// now is the clock behind the palette freshness window. It is a field so
	// tests advance time instead of sleeping; production leaves it at time.Now.
	now func() time.Time
}

// Options controls how the client is constructed.
type Options struct {
	BaseURL  string
	Token    string
	Username string
	Password string
	Insecure bool
	// BackupDir is where flow snapshots are written before every mutating
	// operation. Defaults to "backups" if empty.
	BackupDir string
	// BackupKeep is the rolling backup window retained after each snapshot.
	// The first successful snapshot of this Client is retained in addition.
	// Defaults to 50; set to 0 to disable pruning.
	BackupKeep int
	// SearchBaseURL is the npm-compatible registry searched by SearchNodes.
	// Defaults to "https://registry.npmjs.org" if empty. No env var maps to
	// it: the binary always searches the public registry; tests point it
	// at a fixture.
	SearchBaseURL string
	// SkipVersionProbe disables the Node-RED version probe (GET
	// /settings). Set it in tests whose mock records every request:
	// the probe would show up as an unexpected path. Production
	// clients leave it off - the probe is what makes the runtime
	// version gate work against a local Node-RED (issue #340).
	SkipVersionProbe bool
}

// NewClient builds a Client. Exactly one of (Token) or (Username+Password)
// is expected; if none are provided the client talks to a Node-RED with no
// admin auth (dev only).
func NewClient(opts Options) (*Client, error) {
	if opts.BaseURL == "" {
		return nil, errors.New("BaseURL is required")
	}
	// Normalize: strip trailing slash.
	opts.BaseURL = strings.TrimRight(opts.BaseURL, "/")

	// No client-wide Timeout: it is a blunt per-request ceiling that would
	// also cap slow operations like npm installs. We apply deadlines per call
	// via context instead (see do and the defaultTimeout below).
	httpClient := &http.Client{}
	if opts.Insecure {
		httpClient.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // opt-in
		}
	}

	// Outbound calls to the npm registry (search_nodes) always verify TLS,
	// regardless of NODERED_INSECURE. The insecure flag exists to tolerate a
	// self-signed cert on a local Node-RED; reusing that transport for the
	// public registry would silently disable verification there and open the
	// install path to MITM. See issue #83.
	registryClient := &http.Client{}

	var password *passwordAuth
	if opts.Token == "" && opts.Username != "" {
		password = &passwordAuth{username: opts.Username, password: opts.Password}
		httpClient.CheckRedirect = safeAdminRedirect
	}

	if opts.Insecure {
		// Scope the warning explicitly so operators know the flag does NOT
		// cover outbound calls (e.g. search_nodes against the npm registry).
		slog.Warn("NODERED_INSECURE=true: TLS verification disabled for the Node-RED admin API only; outbound calls still verify TLS",
			"scope", "node-red admin")
	}
	slog.Debug("nodered client created", "base_url", RedactURL(opts.BaseURL))
	bk := opts.BackupKeep
	if bk == 0 {
		bk = defaultBackupKeep
	}
	return &Client{
		baseURL:            opts.BaseURL,
		httpClient:         httpClient,
		staticToken:        opts.Token,
		passwordAuth:       password,
		backupDir:          opts.BackupDir,
		backupKeep:         bk,
		insecure:           opts.Insecure,
		registryClient:     registryClient,
		searchBaseURL:      opts.SearchBaseURL,
		skipVersionProbe:   opts.SkipVersionProbe,
		registeredTypesTTL: defaultRegisteredTypesTTL,
		now:                time.Now,
	}, nil
}

// AuthRequiredMessage tells operators how to configure Node-RED admin credentials.
const AuthRequiredMessage = "Node-RED requires authentication: configure NODERED_USERNAME/NODERED_PASSWORD or NODERED_TOKEN"

// APIError is returned when Node-RED responds with a non-2xx status code.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
}

func (e *APIError) Error() string {
	body := e.Body
	if e.StatusCode == http.StatusUnauthorized {
		body = AuthRequiredMessage
	}
	msg := fmt.Sprintf("nodered %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, body)
	// A 404 with an Express-style "Cannot METHOD /path" body usually means
	// the admin API does not expose that endpoint on this Node-RED version,
	// not that the URL is wrong. Surface the most common guard so the
	// operator has something to check beyond the literal error string.
	if e.StatusCode == http.StatusNotFound {
		if strings.HasPrefix(strings.TrimSpace(e.Body), "Cannot ") {
			msg += " (the admin API does not expose this endpoint on this Node-RED version; " +
				"check the Node-RED release notes or the runtime-state settings gate)"
		}
	}
	return msg
}

// defaultTimeout bounds a request when the caller's context carries no
// deadline of its own. Long operations (npm installs) pass a longer deadline.
const defaultTimeout = 30 * time.Second

// writeGuard takes writeMu and returns a release function the caller defers,
// so every mutating endpoint takes the lock under the same pattern and the
// lock is always released on every path (error or success).
//
// The wait is bound to ctx (issue #347): when the caller's context is done
// the acquisition is abandoned and the refusal says that no action was
// started, so a canceled write does not sit in the queue past its deadline.
//
// Reads (GET endpoints, /context, /settings, etc.) deliberately do NOT
// take this lock — concurrency between a read and a write is fine and
// protects the path from a deadlock against the runtime's own reads.
//
// A dry run is a read, so it does not take the lock either.
func (c *Client) writeGuard(ctx context.Context) (func(), error) {
	if dryRunFrom(ctx) != nil {
		return func() {}, nil
	}
	if err := c.writeMu.LockContext(ctx); err != nil {
		return nil, &WriteLockRefusedError{Cause: err}
	}
	return c.writeMu.Unlock, nil
}

// do performs an HTTP request and decodes the JSON response into out (if
// non-nil). It returns an *APIError on non-2xx responses.
func (c *Client) do(ctx context.Context, method, path string, body interface{}, out interface{}, reqOpts ...func(*http.Request)) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}

	u, err := url.JoinPath(c.baseURL, path)
	if err != nil {
		return fmt.Errorf("building URL: %w", urlErrorReason(err))
	}
	return c.doURL(ctx, method, u, path, body, out, reqOpts...)
}

// doURL is the lower half of do: it takes a fully-resolved URL, builds
// the request, applies auth, and decodes the body. Split out so a
// caller that needs to preserve a query string (which url.JoinPath
// would URL-encode into the path) can build the URL itself.
//
// The errorPath is what APIError.Path records on a non-2xx response.
// It is the path-style segment the caller asked for, not the full URL:
// the tests assert against the path-style segment and the error
// message rendered to the operator should not include a token-bearing
// query string.
func (c *Client) doURL(ctx context.Context, method, u, errorPath string, body interface{}, out interface{}, reqOpts ...func(*http.Request)) error {
	if method != http.MethodGet && dryRunFrom(ctx) != nil {
		return fmt.Errorf("refusing %s %s in a dry run; nothing was changed", method, errorPath)
	}
	var reqBody io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshalling request body: %w", err)
		}
		reqBody = bytes.NewReader(buf)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, reqBody)
	if err != nil {
		return fmt.Errorf("building request: %w", urlErrorReason(err))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.staticToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.staticToken)
	}
	for _, opt := range reqOpts {
		opt(req)
	}

	slog.Debug("nodered request", "method", method, "url", RedactURL(u))

	resp, err := c.sendAdmin(req, "cannot reach Node-RED at "+RedactURL(u))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return &TransportError{Err: fmt.Errorf("reading response body: %w", err)}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       errorPath,
			Body:       c.adminErrorBody(resp, respBody),
		}
	}

	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("decoding response: %w (body: %s)", err, c.adminErrorBody(resp, respBody))
		}
	}
	return nil
}

// getRaw performs a GET and returns the response body verbatim, with
// no JSON decoding. Used by endpoints whose body shape is not
// guaranteed JSON: the runtime log endpoint can return plain text on
// some versions, and we want the same code to handle both.
//
// The path may include a query string; if it does, the caller built it
// with url.Values and it is split off and reattached to the joined URL
// without being percent-encoded into the path. A 4xx/5xx still
// surfaces as *APIError, just like do.
//
// No error carries the query string or the userinfo of the configured
// URL: APIError.Path records the request path only, and a configuration
// error names the reason instead of the URL it failed on. Issue #342.
func (c *Client) getRaw(ctx context.Context, path string) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}

	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, fmt.Errorf("parsing base URL: %w", urlErrorReason(err))
	}
	// Split off the query so we can re-stitch it after joining the
	// path. url.JoinPath would percent-encode the '?'.
	query := ""
	if i := strings.IndexByte(path, '?'); i >= 0 {
		query = path[i+1:]
		path = path[:i]
	}
	joined, err := url.JoinPath(strings.TrimRight(u.String(), "/"), path)
	if err != nil {
		return nil, fmt.Errorf("building URL: %w", urlErrorReason(err))
	}
	if query != "" {
		// Re-parse the joined URL so we can set RawQuery without
		// re-encoding (the query is already encoded by the caller).
		ju, err := url.Parse(joined)
		if err != nil {
			return nil, fmt.Errorf("parsing joined URL: %w", urlErrorReason(err))
		}
		ju.RawQuery = query
		joined = ju.String()
	}

	req, err := http.NewRequestWithContext(ctx, "GET", joined, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", urlErrorReason(err))
	}
	req.Header.Set("Accept", "application/json, text/plain")
	if c.staticToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.staticToken)
	}

	slog.Debug("nodered raw request", "method", "GET", "url", RedactURL(joined))

	resp, err := c.sendAdmin(req, "calling GET "+RedactURL(joined))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &TransportError{Err: fmt.Errorf("reading response body: %w", err)}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Method:     "GET",
			Path:       redactedPath(joined),
			Body:       c.adminErrorBody(resp, respBody),
		}
	}
	return respBody, nil
}

// urlErrorReason drops the URL-bearing wrapper from a *url.Error, so the
// rendered message never echoes the URL it failed on: that URL can carry
// a token in its query string or in its userinfo. The inner reason is
// kept, so the message still says what went wrong. Issue #342.
func urlErrorReason(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// redactedPath returns the path of a URL without its query string, its
// userinfo or its fragment — the form an error may carry. It returns
// "[unparseable URL]" when the input cannot be parsed, so an unparsable
// URL is never echoed back. Issue #342.
func redactedPath(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "[unparseable URL]"
	}
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.User = nil
	parsed.Fragment = ""
	return parsed.Path
}

// BaseURL returns the BaseURL the Client was configured with. Used
// by callers that need to detect loopback test fixtures without
// touching the unexported field.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// RedactURL strips the query string and userinfo from a URL to avoid leaking
// tokens that may be embedded as query parameters. Returns "[unparseable URL]"
// when the input cannot be parsed. Exported (issue #312) so other internal
// packages (config, etc.) can route their log lines through the same helper
// without duplicating the implementation.
func RedactURL(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return "[unparseable URL]"
	}
	parsed.RawQuery = ""
	parsed.User = nil
	return parsed.String()
}

// redactStringURLs walks s and replaces every URL-shaped substring
// (http://, https://, ws://, wss:// up to the next whitespace or
// closing quote / paren) with its redacted form. Used by the
// redactedErr wrapper so a wrapped network error that mentions the
// handshake URL under a different scheme (e.g. the websocket dialer
// reports `Get "http://host/comms?token=..."` even though the
// caller passed a `ws://` URL) is still sanitized. Issue #312.
// terminators: whitespace and the quoting/closing characters that end a URL
// in rendered Go error strings. A URL longer than one line, or one wrapped in
// a non-standard delimiter, is out of scope.
// ponytail: byte scanner over rendered error text. If a future library renders
// URLs in a shape this misses, redact at the source instead of growing the
// terminator list.
func redactStringURLs(s string) string {
	// Scan left-to-right once. We need a single pass to avoid the
	// infinite loop of "replace a URL with a redacted form, which
	// still contains the scheme prefix, so re-find and replace
	// forever". For each hit, replace with RedactURL, then skip
	// past the inserted redacted string.
	terminators := " 	\n\r\"'`)]>"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		matched := false
		for _, prefix := range []string{"https://", "http://", "wss://", "ws://"} {
			if !strings.HasPrefix(s[i:], prefix) {
				continue
			}
			end := len(s)
			for j := i + len(prefix); j < len(s); j++ {
				if strings.IndexByte(terminators, s[j]) >= 0 {
					end = j
					break
				}
			}
			b.WriteString(RedactURL(s[i:end]))
			i = end
			matched = true
			break
		}
		if !matched {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// redactedErr wraps an inner error but renders a sanitized message
// instead of the inner error's own .Error(). Used when the inner
// error's string is known to embed a token-bearing URL (e.g. the
// *url.Error from net/http.Client.Do, or the multi-level error
// from coder/websocket that mentions a re-derived http://
// handshake URL). errors.Is/As still work via Unwrap; only the
// rendered string changes. Issue #312.
//
// The render is "inner.Error() with every URL-shaped substring
// replaced by its redacted form" so the inner's structure
// (e.g. "Get \"URL\": connect: connection refused") is preserved
// while the token is removed regardless of which URL the inner
// mentioned.
type redactedErr struct {
	inner error
}

func (e *redactedErr) Error() string {
	return redactStringURLs(e.inner.Error())
}

func (e *redactedErr) Unwrap() error { return e.inner }

// redactedWrap returns a wrapped error whose rendered message
// sanitizes every URL-shaped substring. errors.Is/As continue to
// work because Unwrap is preserved.
func redactedWrap(inner error) error {
	return &redactedErr{inner: inner}
}
