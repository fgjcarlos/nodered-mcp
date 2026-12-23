package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// runtimeInfoProbeTimeout bounds each probe the handler runs. We
// keep this short: get_runtime_info is itself a tool call, and the
// user is going to wait the entire stack's defaultTimeout (30s) if
// we let these hang.
const runtimeInfoProbeTimeout = 5 * time.Second

// runtimeInfo is the JSON shape the operator sees. Keep the field
// names stable — the audit fed a similar shape to a UI mock, and a
// downstream consumer is more than likely to exist.
type runtimeInfo struct {
	NodeRed struct {
		Version      string          `json:"version"`
		VersionKnown bool            `json:"versionKnown"`
		Settings     json.RawMessage `json:"settings,omitempty"`
		RuntimeState json.RawMessage `json:"runtimeState,omitempty"`
	} `json:"nodeRed"`
	MCP struct {
		Version                string                             `json:"version"`
		NodeRedVersionDetected bool                               `json:"nodeRedVersionDetected"`
		CapabilityMatrix       map[string]string                  `json:"capabilityMatrix"`
		CapabilityGuidance     map[string]capabilityGuidanceEntry `json:"capabilityGuidance"`
	} `json:"mcp"`
}

// capabilityGuidanceEntry is the reason/remedy pair attached to a
// non-ok capability entry. reason is required when the entry is
// present; remedy is omitted when we have no concrete next step
// (e.g. unknown runtime — we don't know what would fix it).
type capabilityGuidanceEntry struct {
	Reason string `json:"reason"`
	Remedy string `json:"remedy,omitempty"`
}

// handleGetRuntimeInfo reports the MCP's view of the runtime. It
// is a *companion* to get_diagnostics, not a replacement: that
// tool returns Node-RED's own report (memory, OS, runtime state);
// this one answers "what can this MCP actually do here?".
//
// The handler is best-effort unless access to /settings is denied or
// Node-RED cannot be reached: a matrix built without a runtime would be
// made up. Other probe failures leave the affected tools unknown.
func (s *Server) handleGetRuntimeInfo(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	slog.Debug("tool: get_runtime_info")

	settingsCtx, cancel := probeCtx(ctx, runtimeInfoProbeTimeout)
	raw, err := s.nrClient.GetSettings(settingsCtx)
	cancel()
	if err != nil {
		var apiErr *nodered.APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden) {
			return mcp.NewToolResultError(nodered.AuthRequiredMessage), nil
		}
		slog.Warn("get_runtime_info: /settings probe failed", "error", err)
		if isUnreachable(err) {
			return mcp.NewToolResultError(fmt.Sprintf(
				"Node-RED is unreachable, so no capability was checked: %v. "+
					"Check that Node-RED is running at %s and that NODERED_URL is correct, then call get_runtime_info again.",
				err, nodered.RedactURL(s.nrClient.BaseURL()))), nil
		}
	}
	probe := s.runtimeProbe(ctx, raw)
	if err != nil {
		probe.SettingsError = probeFailure(err)
	}

	var info runtimeInfo
	info.NodeRed.Version = probe.NodeRedVersion.String()
	info.NodeRed.VersionKnown = probe.NodeRedVersion.Known
	info.MCP.Version = s.version
	info.MCP.NodeRedVersionDetected = probe.NodeRedVersion.Known
	matrix := noderedCapabilityMatrix(probe)
	info.MCP.CapabilityMatrix = make(map[string]string, len(matrix))
	info.MCP.CapabilityGuidance = make(map[string]capabilityGuidanceEntry, len(matrix))
	for tool, cap := range matrix {
		info.MCP.CapabilityMatrix[tool] = string(cap)
		// ok carries nothing — absence is the signal that the
		// tool is fine. Every other capability owes the operator
		// a reason (and a remedy where a concrete next step
		// exists), derived from the same probe the matrix used.
		if reason, remedy := capabilityGuidance(tool, cap, probe); reason != "" {
			info.MCP.CapabilityGuidance[tool] = capabilityGuidanceEntry{Reason: reason, Remedy: remedy}
		}
	}

	// Settings + runtimeState come from /settings; we keep them as
	// raw JSON so we do not pin ourselves to NR's schema. Missing
	// fields surface as nil and are dropped by `omitempty`.
	info.NodeRed.Settings = extractRuntimeInfoSubdoc(raw, "flowFile")
	info.NodeRed.RuntimeState = extractRuntimeInfoSubdoc(raw, "runtimeState")

	return mcp.NewToolResultText("```json\n" + prettyJSON(mustMarshal(info)) + "\n```"), nil
}

// isUnreachable reports whether a request failed without an HTTP answer,
// either on its own connection or on the admin login that precedes it.
func isUnreachable(err error) bool {
	var login *nodered.LoginUnreachableError
	return errors.As(err, &login) || isTransportError(err)
}

// probeFailure names why a probe gave no usable answer. It never repeats the
// response body: that can be a whole HTML page, or carry something private.
func probeFailure(err error) string {
	var apiErr *nodered.APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("HTTP %d", apiErr.StatusCode)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return "the response is not valid JSON"
	}
	return err.Error()
}

// runtimeProbe runs the I/O probes the matrix needs and packages them
// into a RuntimeProbe, together with what the /comms tails observed.
// Each probe uses its own deadline so a slow Node-RED cannot stall the
// others.
func (s *Server) runtimeProbe(ctx context.Context, settings json.RawMessage) RuntimeProbe {
	p := RuntimeProbe{DebugStreamEnabled: s.debugStream}

	// What did the /comms tails actually do? The opt-in above is
	// configuration; this is the observation the matrix classifies
	// from (issue #341).
	p.DebugStream = s.debugStreamObservation()
	p.StatusStream = s.statusStreamObservation()

	// 1. NR version, from the same /settings response. The cache is only
	// the fallback: it remembers a failed probe for a while, so a runtime
	// that has just come up would still read as undetected (issue #507).
	p.NodeRedVersion = parseSettingsVersion(settings)
	if !p.NodeRedVersion.Known {
		versionCtx, versionCancel := probeCtx(ctx, runtimeInfoProbeTimeout)
		defer versionCancel()
		p.NodeRedVersion = s.nrClient.NodeRedVersion(versionCtx)
	}

	// 2. Runtime-state gate, from the same /settings response shown to the user.
	p.RuntimeStateEnabled = parseRuntimeStateEnabled(settings)

	// 3. /logs mounted? Stock NR < 5.x exposed it; stock 5.x
	// does not. Use the typed Logs() helper and treat the 404 as
	// "endpoint_not_mounted".
	p.RuntimeLogsMounted, p.RuntimeLogsError = probeLogsMounted(s, ctx)

	// 4. /diagnostics mounted? Added in NR 3.1; the typed
	// GetDiagnostics() handles the 404/403 distinction for us.
	p.DiagnosticsMounted = probeDiagnosticsMounted(s, ctx)

	return p
}

// probeLogsMounted reports whether GET /logs exists. Stock NR 5.x
// returns 404, the only answer that proves it does not. A 4xx other
// than 404 (rare on this endpoint) is treated as mounted — the runtime
// considered the request. A 5xx or a transport failure proves neither,
// so it is returned as the failure.
func probeLogsMounted(s *Server, parent context.Context) (mounted bool, failure string) {
	ctx, cancel := context.WithTimeout(parent, runtimeInfoProbeTimeout)
	defer cancel()
	_, err := s.nrClient.GetRuntimeLogs(ctx, 0)
	if err == nil {
		return true, ""
	}
	var apiErr *nodered.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode < 500 {
		return apiErr.StatusCode != http.StatusNotFound, ""
	}
	return false, probeFailure(err)
}

// probeDiagnosticsMounted returns true when GET /diagnostics is
// reachable. The handler translates 403 at call time; for the
// capability matrix we only care whether the endpoint exists.
func probeDiagnosticsMounted(s *Server, parent context.Context) bool {
	ctx, cancel := context.WithTimeout(parent, runtimeInfoProbeTimeout)
	defer cancel()
	_, err := s.nrClient.GetDiagnostics(ctx)
	if err == nil {
		return true
	}
	var apiErr *nodered.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode < 500 {
		return apiErr.StatusCode != http.StatusNotFound
	}
	return false
}

// extractRuntimeInfoSubdoc pulls a single sub-object out of
// /settings for the operator. Returns nil when the key is absent
// or unparseable.
func extractRuntimeInfoSubdoc(raw json.RawMessage, key string) json.RawMessage {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	if v, ok := doc[key]; ok {
		return v
	}
	return nil
}

// parseSettingsVersion reads the version out of /settings. A missing or
// unparseable one is the zero Version (Known == false).
func parseSettingsVersion(raw json.RawMessage) nodered.Version {
	var doc struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nodered.Version{}
	}
	return nodered.ParseVersion(doc.Version)
}

// parseRuntimeStateEnabled returns true when settings.runtimeState
// parses to {"enabled": true}. Anything else (missing key, wrong
// type, enabled: false) returns false.
func parseRuntimeStateEnabled(raw json.RawMessage) bool {
	var doc struct {
		RuntimeState struct {
			Enabled bool `json:"enabled"`
		} `json:"runtimeState"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	return doc.RuntimeState.Enabled
}

// probeCtx attaches the per-probe timeout to the caller's
// context. Each call gets its own cancel func; the handler is
// single-shot so defer cancel() in the caller is fine — but we
// attach a best-effort deferred cancel here so a leaking goroutine
// never accumulates on long-lived test fixtures.
func probeCtx(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, timeout)
}

func mustMarshal(v interface{}) []byte {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		// Marshal on the typed struct should never fail; the
		// indirection through interface{} exists so we can swap
		// in a logger at the call site.
		slog.Error("runtime_info marshal failed", "error", err)
		return []byte(`{"error":"encode failed"}`)
	}
	return b
}
