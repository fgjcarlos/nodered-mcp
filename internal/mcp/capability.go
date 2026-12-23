package mcp

import (
	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// Capability is the status of a single tool against the runtime
// the MCP is currently connected to. The strings are stable — they
// land in the JSON the operator reads, and a future audit will grep
// for them. Keep the vocabulary tight; if a new failure mode
// appears, add a new constant rather than reusing one.
type Capability string

const (
	CapOK                 Capability = "ok"
	CapVersionTooLow      Capability = "version_too_low"
	CapEndpointNotMounted Capability = "endpoint_not_mounted"
	CapSettingDisabled    Capability = "setting_disabled"
	CapStreamDisabled     Capability = "stream_disabled"
	CapStreamDisconnected Capability = "stream_disconnected"
	CapStreamUnavailable  Capability = "stream_unavailable"
	CapStreamUnknown      Capability = "stream_unknown"
	CapUnavailableUnknown Capability = "unknown" // the deciding probe gave no usable answer
)

// StreamState is what the MCP observed about one /comms WebSocket
// tail. It is an observation, not a setting: the MCP_DEBUG_STREAM
// opt-in says the operator asked for the stream, this says whether it
// works (issue #341).
type StreamState string

const (
	// StreamStateConnected: the tail is connected right now.
	StreamStateConnected StreamState = "connected"
	// StreamStateDisconnected: the tail dialled and failed — the last
	// error is known.
	StreamStateDisconnected StreamState = "disconnected"
	// StreamStateUnknown: the tail has not reported a connection yet.
	// It may be still connecting, or the runtime may be unreachable.
	StreamStateUnknown StreamState = "unknown"
	// StreamStateUnavailable: no tail exists at all — the /comms
	// endpoint could not be derived from the configured Node-RED URL.
	StreamStateUnavailable StreamState = "unavailable"
)

// StreamObservation is one tail's observed state at probe time.
type StreamObservation struct {
	State     StreamState
	LastError string
}

// RuntimeProbe is the slice of runtime state get_runtime_info
// needs to classify each tool. Populate it once per tool call —
// the probes that feed it have their own deadlines.
//
// runtimeLogsMounted / diagnosticsMounted reflect what the
// runtime actually responds to, not what its settings advertise.
// runtimeStateEnabled is the parsed value of
// settings.runtimeState.enabled from /settings; we do NOT probe
// /flows/state to learn it (that's circular — the probe would
// itself fail with a different code if the gate is closed).
type RuntimeProbe struct {
	NodeRedVersion      nodered.Version
	RuntimeStateEnabled bool
	// SettingsError and RuntimeLogsError say why a probe got no usable
	// answer; empty means it got one. A failed probe is evidence of nothing,
	// so the tool it would classify is unknown (issue #507).
	SettingsError    string
	RuntimeLogsError string
	// DebugStreamEnabled is the operator's opt-in (MCP_DEBUG_STREAM):
	// configuration, not evidence that the stream works.
	DebugStreamEnabled bool
	// DebugStream and StatusStream are what the MCP observed of the two
	// /comms tails — the debug one behind get_debug_messages and the
	// status one behind get_node_status. They are separate tails with
	// separate lifetimes, so they can differ.
	DebugStream        StreamObservation
	StatusStream       StreamObservation
	RuntimeLogsMounted bool // GET /logs did not 404
	DiagnosticsMounted bool // GET /diagnostics did not 404/403
}

// noderedCapabilityMatrix classifies every tool in the MCP against
// the running runtime. The matrix is the single source of truth
// that get_runtime_info renders to JSON — adding a new tool with a
// gate means adding the classification here.
//
// Pure function: no I/O, no globals, testable in isolation.
func noderedCapabilityMatrix(p RuntimeProbe) map[string]Capability {
	matrix := make(map[string]Capability, len(nodered_min_version_for)+6)

	for tool, minVer := range nodered_min_version_for {
		matrix[tool] = classifyVersionedTool(tool, minVer, p.NodeRedVersion)
	}

	// Tools gated by settings or by an observed runtime state, not by
	// version. The order matters for readability of the JSON: state
	// tools first, then stream tools, then the rest.
	// GET /flows/state requires Node-RED 3.0.0; only POST is
	// gated by settings.runtimeState.enabled (#406).
	matrix["set_flows_state"] = classifySettingTool(p)
	matrix["get_node_status"] = classifyStreamTool(p.DebugStreamEnabled, p.StatusStream)
	matrix["get_debug_messages"] = classifyStreamTool(p.DebugStreamEnabled, p.DebugStream)
	matrix["get_runtime_logs"] = classifyRuntimeLogsTool(p)

	return matrix
}

// capabilityGuidance derives a (reason, remedy) pair for a single
// non-ok capability, using only the fields on the same RuntimeProbe
// the matrix already used. ok returns ("", ""): absence is the
// signal. unknown stays explicit — we do not know what would fix
// it, so the remedy is empty rather than guessed.
//
// Pure, no I/O: lives next to the classifiers and is testable the
// same way.
//
// ponytail: guidance is derived only from RuntimeProbe fields, so
// a capability whose cause is not probed (e.g. a future per-tool
// feature flag the matrix already reports) gets a generic-but-honest
// reason rather than a fabricated one. Upgrade path: thread an
// operator-supplied hint map through RuntimeProbe when a real case
// appears, then consult it here.
func capabilityGuidance(tool string, cap Capability, p RuntimeProbe) (reason, remedy string) {
	switch cap {
	case CapOK:
		return "", ""
	case CapUnavailableUnknown:
		return unknownReason(tool, p), ""
	case CapVersionTooLow:
		min, ok := MinVersionForKnown(tool)
		if !ok {
			return "Node-RED is below the minimum version required by this tool, and the tool has no registered minimum", "Upgrade Node-RED to a version that supports this tool"
		}
		return "Node-RED " + p.NodeRedVersion.String() + " is below the " + min.String() + " minimum required by " + versionedFeature(tool),
			"Upgrade Node-RED to at least " + min.String()
	case CapSettingDisabled:
		// parseRuntimeStateEnabled collapses "enabled: false" and "no
		// runtimeState key" into one false. Only the first is a gate the
		// operator closed, so state the observation and not a verdict.
		return "the runtime-state setting did not read as enabled; settings.runtimeState.enabled was false or absent",
			"Set settings.runtimeState.enabled to true in settings.js (or via the runtime settings UI) and restart Node-RED"
	case CapStreamDisabled:
		// The matrix assigns stream_disabled only when the opt-in is
		// off, so the flag is the evidence behind the state.
		return "the /comms stream is disabled: MCP_DEBUG_STREAM is off",
			"Set MCP_DEBUG_STREAM=true (or pass --debug-stream) and restart the MCP; some Node-RED versions are unstable on this WebSocket"
	case CapStreamDisconnected:
		// The error can come from an unreachable runtime, from a token
		// Node-RED rejected, or from the /comms handshake itself, so
		// the remedy stays neutral and the reason carries the error.
		reason := "the /comms WebSocket is not connected to Node-RED"
		if err := streamObservationFor(tool, p).LastError; err != "" {
			reason += ": " + err
		}
		return reason,
			"Fix the cause named in the reason (reachability, the admin token, or the Node-RED /comms endpoint) and call get_runtime_info again; the tail retries on its own with backoff"
	case CapStreamUnavailable:
		return "the /comms WebSocket endpoint could not be derived from the configured Node-RED URL",
			"Point the Node-RED base URL at an http/https address (it becomes the ws/wss /comms endpoint) and restart the MCP"
	case CapStreamUnknown:
		// The tail exists but has never reported a connection and
		// recorded no error: it is still dialling, or the dial is
		// hanging against a host that swallows packets.
		return "the /comms WebSocket has not reported a connection yet",
			"Call get_runtime_info again shortly; if it stays unknown, check that Node-RED is reachable on the configured URL"
	case CapEndpointNotMounted:
		if !p.RuntimeLogsMounted {
			return "GET /logs is not mounted on this Node-RED (stock 5.x removed the admin endpoint)",
				"Read the runtime's own output instead: its stdout (journalctl for a systemd service, docker logs for a container), or the file a logging handler writes if one is configured in settings.js"
		}
		return "the admin endpoint this tool depends on is not mounted on this Node-RED",
			"Re-enable the endpoint on the Node-RED side, or use a tool that does not require it"
	default:
		return "capability " + string(cap) + " is not currently available", ""
	}
}

// unknownReason names the probe that left a tool undetermined.
func unknownReason(tool string, p RuntimeProbe) string {
	switch {
	case tool == "set_flows_state" && p.SettingsError != "":
		return "GET /settings failed: " + p.SettingsError + "; the runtime-state setting could not be read"
	case tool == "get_runtime_logs" && p.RuntimeLogsError != "":
		return "GET /logs failed: " + p.RuntimeLogsError + "; whether the endpoint is mounted is not known"
	default:
		return "Node-RED version was not detected; capability is unknown until the runtime's version is visible to the MCP"
	}
}

// classifyStreamTool classifies one /comms-backed tool from the
// operator's opt-in plus what the MCP observed of that tool's tail.
// The opt-in alone never yields ok: an enabled flag says the stream
// was asked for, not that it works (issue #341).
func classifyStreamTool(enabled bool, observed StreamObservation) Capability {
	if !enabled {
		return CapStreamDisabled
	}
	switch observed.State {
	case StreamStateConnected:
		return CapOK
	case StreamStateDisconnected:
		return CapStreamDisconnected
	case StreamStateUnavailable:
		return CapStreamUnavailable
	default:
		return CapStreamUnknown
	}
}

// observeTail maps a tail's raw observation onto the matrix's
// vocabulary. Three situations must stay apart: a tail that never
// dialled ("we do not know yet"), a tail whose dial failed ("we tried
// and it failed") and a tail that was connected and then dropped
// ("we had it and lost it").
func observeTail(connected, everConnected bool, lastError string) StreamObservation {
	switch {
	case connected:
		return StreamObservation{State: StreamStateConnected}
	case everConnected || lastError != "":
		return StreamObservation{State: StreamStateDisconnected, LastError: lastError}
	default:
		return StreamObservation{State: StreamStateUnknown}
	}
}

// streamObservationFor returns the observation that belongs to a tool.
func streamObservationFor(tool string, p RuntimeProbe) StreamObservation {
	switch tool {
	case "get_node_status":
		return p.StatusStream
	case "get_debug_messages":
		return p.DebugStream
	}
	return StreamObservation{}
}

// classifyVersionedTool picks version_too_low when the running
// Node-RED is below the minimum, and unknown when the probe did
// not return a parseable version (NR is reachable but the version
// field is missing). Every other state is ok — the tool will run,
// and a sub-tool may fail at runtime if its own gate is closed.
func classifyVersionedTool(_ string, min nodered.Version, running nodered.Version) Capability {
	if !running.Known {
		return CapUnavailableUnknown
	}
	if running.AtLeast(min.Major, min.Minor, min.Patch) {
		return CapOK
	}
	return CapVersionTooLow
}

// classifySettingTool returns setting_disabled when the runtime
// state gate is closed, unknown when /settings could not be read, ok
// otherwise. Kept separate from the versioned classifier so a future
// gate (different setting) only needs to be wired in one place.
func classifySettingTool(p RuntimeProbe) Capability {
	if p.SettingsError != "" {
		return CapUnavailableUnknown
	}
	if !p.RuntimeStateEnabled {
		return CapSettingDisabled
	}
	return CapOK
}

// classifyRuntimeLogsTool: get_runtime_logs only reads GET /logs,
// which is not part of the stock Node-RED 5.x admin API. When the
// probe shows the endpoint is gone (404) we classify the tool as
// endpoint_not_mounted, regardless of stream state; a probe that got
// no usable answer leaves it unknown. There is no
// fallback: the tool never reads a local file (#407), so the remedy
// points the operator at the runtime's own output.
func classifyRuntimeLogsTool(p RuntimeProbe) Capability {
	if p.RuntimeLogsError != "" {
		return CapUnavailableUnknown
	}
	if !p.RuntimeLogsMounted {
		return CapEndpointNotMounted
	}
	return CapOK
}

// DiagnosticsMounted remains on RuntimeProbe even though no
// classifier reads it today — the JSON consumer still wants to
// know whether the admin API actually served /diagnostics when
// the matrix was built. Keeping it on the struct preserves that
// signal for future use without re-running the loop.
