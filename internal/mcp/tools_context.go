package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

// handleGetContext reads a context store, or one key within it.
func (s *Server) handleGetContext(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	scope, err := req.RequireString("scope")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	id := req.GetString("id", "")
	key := req.GetString("key", "")
	slog.Debug("tool: get_context", "scope", scope, "id", id, "key", key)

	raw, err := s.nrClient.GetContext(ctx, scope, id, key)
	if err != nil {
		slog.Error("get_context failed", "error", err, "scope", scope, "id", id)
		return toolResultError(err, fmt.Sprintf("reading context: %v", err))
	}
	// An empty store is a legitimate answer and a common one. Saying so beats
	// returning "{}" and letting the model read it as a failure.
	if trimmed := strings.TrimSpace(string(raw)); trimmed == "" || trimmed == "{}" || trimmed == `{"memory":{}}` {
		// For node/flow scope, verify the id actually exists so a typo'd id
		// surfaces as "not found" rather than silently looking like empty context.
		// (Node-RED returns HTTP 200 {} for any unknown id — issue #105.)
		if (scope == "node" || scope == "flow") && id != "" {
			exists, lookupErr := s.nrClient.NodeExists(ctx, id)
			if lookupErr == nil && !exists {
				return mcp.NewToolResultError(fmt.Sprintf(
					"%s id %q not found in current deployment", scope, id,
				)), nil
			}
		}
		return mcp.NewToolResultText(fmt.Sprintf(
			"No context values are set for scope %q%s.", scope, describeContextTarget(id, key),
		)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("```json\n%s\n```", prettyJSON(raw))), nil
}

// describeContextTarget renders the id/key part of a context message, so the
// empty-store reply names exactly what was looked up.
func describeContextTarget(id, key string) string {
	switch {
	case id != "" && key != "":
		return fmt.Sprintf(" (id %q, key %q)", id, key)
	case id != "":
		return fmt.Sprintf(" (id %q)", id)
	case key != "":
		return fmt.Sprintf(" (key %q)", key)
	}
	return ""
}

// handleSetContext writes to Node-RED context via the managed helper.
//
// Flow:
//  1. Lazy-provision the helper flow tab + inject + function on first
//     call (see ensureSetContextHelper in setcontext.go).
//  2. Build a JSON body containing the (scope, key, value) and the
//     magic __user_inject_props__ field that makes the POST
//     /inject/:id body become the inject's msg on Node-RED 5.x.
//  3. POST the body to /inject/<helper-inject-id>. The function node
//     downstream reads msg and writes to global/flow/context.
//
// Scope "node" writes to the helper's function node's own context;
// scope "flow" writes to the helper's flow context. Both are
// limitations of how a function node reaches context, not of this
// tool — the description states this so callers do not assume
// arbitrary-target writes.
func (s *Server) handleSetContext(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	scope, err := req.RequireString("scope")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	key, err := req.RequireString("key")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	path, _ := req.GetArguments()["path"].(bool)
	if strings.ContainsAny(key, ".[") && !path {
		return mcp.NewToolResultError(`key contains "." or "["; pass path: true to write a context path`), nil
	}
	valueRaw, err := req.RequireString("value")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	id := req.GetString("id", "")
	slog.Debug("tool: set_context", "scope", scope, "id", id, "key", key)

	// Scope + id shape mirrors get_context so a caller that reads
	// with one and writes with the other cannot get a silent
	// mismatch. For "global" the id is ignored by the runtime; for
	// the other two it is required AND must point at the helper's
	// own target, because the helper is the only place that can
	// actually accept the write.
	value, err := parseSetContextValue(scope, valueRaw)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// Version gate (issue #316). The whole body of set_context
	// depends on the __user_inject_props__ override that only
	// behaves as documented on Node-RED 5.x; a refused call
	// must provision no flow tab, no inject and no function
	// node, so the check sits above the lock. Argument and
	// scope validation stay above the gate so a caller who
	// forgot a required field still sees a field error rather
	// than a misleading version error.
	//
	// Issue #340: the gate resolves the version itself (a
	// read-only probe) instead of reading a cold cache, so an
	// old runtime is refused on the first call rather than on
	// whichever later call happened to warm the cache.
	if refuse, msg := RefuseForVersion("set_context", s.resolveVersion(ctx)); refuse {
		return mcp.NewToolResultError(msg), nil
	}

	if scope != "global" && id == "" {
		return mcp.NewToolResultError(validateContextTarget(scope, id, &setContextHelper{})), nil
	}

	return s.dispatchSetContext(ctx, scope, id, key, value)
}

// dispatchSetContext runs only after argument/version validation. Keep runtime
// selection and inject dispatch together under the helper lifecycle lock.
func (s *Server) dispatchSetContext(ctx context.Context, scope, id, key string, value any) (*mcp.CallToolResult, error) {
	// The validation, the helper selection, and the inject must all
	// run under the same lock acquisition: that is what makes a
	// restore_backup unable to nil s.ctxHelper out from under us
	// (issue #310). The lock is held for the whole critical
	// section, so the helper observed here is the same one the
	// inject dispatches against.
	if err := s.ctxHelperMu.LockContext(ctx); err != nil {
		return mcp.NewToolResultError("waiting for context helper lock: " + err.Error() + "; no action was started"), nil
	}
	defer s.ctxHelperMu.Unlock()
	helper, justProvisioned, err := s.ensureContextHelperTarget(ctx, scope, id)
	if err != nil {
		if _, validation := err.(contextTargetError); validation {
			return mcp.NewToolResultError(err.Error()), nil
		}
		slog.Error("set_context: provisioning helper failed", "error", err)
		return toolResultError(err, fmt.Sprintf("provisioning set_context helper: %v", err))
	}

	if errMsg := validateContextTarget(scope, id, helper); errMsg != "" {
		return mcp.NewToolResultError(errMsg), nil
	}

	// Build the inject body. The shape is:
	//   { "scope": "...", "key": "...", "value": <any>, "id": "...",
	//     "__user_inject_props__": [] }
	// The first four become the inject's msg; the last one is the
	// flag that makes the body actually arrive as msg (see
	// InjectNodeWithBody docs and the 20-inject.js handler).
	body := map[string]any{
		"scope":                 scope,
		"key":                   key,
		"value":                 value,
		"id":                    id,
		"__user_inject_props__": []any{},
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding set_context body: %v", err)), nil
	}

	if err := s.injectWithProvisioningRetry(ctx, helper.injectID, bodyBytes, justProvisioned); err != nil {
		slog.Error("set_context failed", "error", err, "scope", scope, "id", id, "key", key)
		return toolResultError(err, fmt.Sprintf("dispatching set_context: %v", err))
	}

	return s.setContextSuccessResult(scope, key, value, helper), nil
}

// parseSetContextValue validates the scope before decoding the JSON value.
func parseSetContextValue(scope, valueRaw string) (any, error) {
	switch scope {
	case "global", "flow", "node":
	default:
		return nil, fmt.Errorf(`scope must be "global", "flow" or "node", got %q`, scope)
	}

	var value any
	if err := json.Unmarshal([]byte(valueRaw), &value); err != nil {
		return nil, fmt.Errorf(
			"value is not valid JSON: %v (pass it as a JSON-encoded string, e.g. \"42\" or \"\\\"hello\\\"\")",
			err,
		)
	}
	return value, nil
}

// setContextSuccessResult renders the completed write and its version notice.
func (s *Server) setContextSuccessResult(scope, key string, value any, helper *setContextHelper) *mcp.CallToolResult {
	// If the version was never detected, RefuseForVersion let the
	// call through (no evidence of incompatibility) but the caller
	// still needs to know the call was not verified. Append the
	// notice only in that case; known-supported runs stay quiet.
	notice := ""
	if !s.nrClient.CachedNodeRedVersion().Known {
		notice = UnknownVersionNotice
	}
	return mcp.NewToolResultText(fmt.Sprintf(
		"Set context %s key %q to %s (via helper flow %q, inject %q). "+
			"Read it back with get_context; the helper is reused, not re-created.%s",
		scope, key, prettyJSONValue(value), helper.flowID, helper.injectID, notice,
	))
}

// validateContextTarget enforces the scope/id invariants for set_context.
// "global" needs no id; "flow" and "node" require the id and it must
// point at the helper's own target (the only place that can actually
// accept the write). Returns an empty string on success, or the error
// message to surface to the caller.
//
// Extracted from handleSetContext so each function stays under the
// complexity-15 threshold (issue #73).
func validateContextTarget(scope, id string, helper *setContextHelper) string {
	switch scope {
	case "flow":
		if id == "" {
			return `scope "flow" requires an id; call list_flows to find the helper flow labelled "__mcp_context_helper__"`
		}
		if id != helper.flowID && !(id == setContextHelperFlowID && helper.flowAliasAllowed) {
			return fmt.Sprintf(
				`scope "flow" can only target the helper's own flow context, so the id must be the helper flow id (got %q); call list_flows to discover it`,
				id,
			)
		}
	case "node":
		if id == "" {
			return `scope "node" requires an id; call list_flows to find the function node named "__mcp_context_helper_set__"`
		}
		if id != helper.functionID && !(id == setContextHelperFunctionID && helper.functionAliasAllowed) {
			return fmt.Sprintf(
				`scope "node" can only target the helper's function node's own context, so the id must be the helper function id (got %q)`,
				id,
			)
		}
	}
	return ""
}

// prettyJSONValue renders a decoded value the way get_context shows one:
// as JSON. Used in the success reply so the caller sees exactly what
// was written (an int, a string, an object) instead of having to parse
// prose.
func prettyJSONValue(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// handleGetFlowsState returns the current runtime state of Node-RED.
