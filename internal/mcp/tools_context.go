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
	records, err := s.contextRecords(ctx, raw, key)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("decoding context: %v", err)), nil
	}
	// Node-RED can return an empty response for a nonexistent id (issue #105).
	if len(records) == 0 && scope != "global" && id != "" {
		exists, lookupErr := s.nrClient.NodeExists(ctx, id)
		if lookupErr == nil && !exists {
			return mcp.NewToolResultError(fmt.Sprintf("%s id %q not found in current deployment", scope, id)), nil
		}
	}
	payload, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding context: %v", err)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("```json\n%s\n```", payload)), nil
}

// handleSetContext writes through temporary nodes on a revisioned Node-RED 5.x deployment.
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
	value, err := req.RequireString("value")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	id := req.GetString("id", "")
	if scope != "global" && scope != "flow" {
		return mcp.NewToolResultError(`scope must be "global" or "flow"; writes to another node's private context are not supported`), nil
	}
	if !json.Valid([]byte(value)) {
		return mcp.NewToolResultError(`value is not valid JSON; pass it as a JSON-encoded string`), nil
	}
	if scope == "flow" && id == "" {
		return mcp.NewToolResultError(`scope "flow" requires an id (the target flow tab id)`), nil
	}
	if s.readOnly {
		return mcp.NewToolResultError("set_context is not available in read-only mode"), nil
	}
	if err := s.nrClient.CheckContextHelperTypes(); err != nil {
		return toolResultError(err, err.Error())
	}
	if refuse, msg := RefuseForVersion("set_context", s.resolveVersion(ctx)); refuse {
		return mcp.NewToolResultError(msg), nil
	}
	if err := s.ctxHelperMu.LockContext(ctx); err != nil {
		return mcp.NewToolResultError("waiting for context helper lock: " + err.Error() + "; no action was started"), nil
	}
	defer s.ctxHelperMu.Unlock()
	if err := s.nrClient.SetContext(ctx, scope, id, key, json.RawMessage(value)); err != nil {
		return toolResultError(err, fmt.Sprintf("setting context: %v", err))
	}
	return mcp.NewToolResultText(fmt.Sprintf("Set context %s key %q. Temporary helper removed.", scope, key)), nil
}
