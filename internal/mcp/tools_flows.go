package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

func flowIDArg(req mcp.CallToolRequest) (string, error) {
	args := req.GetArguments()
	id, idOK := args["id"].(string)
	if _, supplied := args["id"]; supplied && !idOK {
		return "", errors.New(`argument "id" is not a string`)
	}
	flowID, flowIDOK := args["flow_id"].(string)
	if _, supplied := args["flow_id"]; supplied && !flowIDOK {
		return "", errors.New(`argument "flow_id" is not a string`)
	}
	if idOK && flowIDOK && id != flowID {
		return "", errors.New("id and flow_id must match")
	}
	if id == "" {
		id = flowID
	}
	if id == "" {
		return "", errors.New("id or flow_id is required")
	}
	return id, nil
}

// handleListFlows returns a map of the instance, compact by default.
//
// The full flow config of a real instance runs to tens of thousands of tokens,
// so dumping it on every call would spend the context before any work starts.
// Summary is therefore the default and "full" is opt-in.
func (s *Server) handleListFlows(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	detail := req.GetString("detail", "summary")
	if detail != "summary" && detail != "full" {
		return mcp.NewToolResultError(fmt.Sprintf("detail must be \"summary\" or \"full\", got %q", detail)), nil
	}
	force := req.GetBool("force", false)
	slog.Debug("tool: list_flows", "detail", detail, "force", force)

	raw, err := s.nrClient.ListFlows(ctx)
	if err != nil {
		slog.Error("list_flows failed", "error", err)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	if len(raw) == 0 {
		raw = []byte("[]")
	}

	if detail == "full" {
		nodeCount := nodered.SummarizeFlows(raw).TotalNodes
		if !force && nodeCount > s.listFlowsFullThreshold {
			return mcp.NewToolResultText(fmt.Sprintf(
				"This flow config has %d nodes which may exhaust the model context. "+
					"Pass force=true to retrieve it anyway, or use get_flow to fetch one tab at a time.",
				nodeCount,
			)), nil
		}
		return mcp.NewToolResultText(fmt.Sprintf(
			"Found %d flow tab(s) in Node-RED (full configuration).\n\n```json\n%s\n```",
			nodered.FlowTabCount(raw), prettyJSON(raw),
		)), nil
	}

	overview := nodered.SummarizeFlows(raw)
	out, err := json.MarshalIndent(overview, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding summary: %v", err)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf(
		"%d flow tab(s), %d subflow(s), %d node(s) total.\n\n```json\n%s\n```\n\n"+
			"This is a summary: node bodies are omitted. Use search_flows to locate "+
			"specific nodes, get_flow to fetch one tab in full, or list_flows with "+
			"detail=\"full\" for the entire configuration.",
		len(overview.Tabs), len(overview.Subflows), overview.TotalNodes, string(out),
	)), nil
}

// handleSearchFlows finds nodes across every flow without returning them all.

// handleSearchFlows finds nodes across every flow without returning them all.
func (s *Server) handleSearchFlows(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query := req.GetString("query", "")
	nodeType := req.GetString("type", "")
	// mcp-go hands number arguments over as float64.
	limit := int(req.GetFloat("limit", 20))
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	slog.Debug("tool: search_flows", "query", query, "type", nodeType, "limit", limit)

	raw, err := s.nrClient.ListFlows(ctx)
	if err != nil {
		slog.Error("search_flows failed", "error", err)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}

	matches, total := nodered.SearchFlows(raw, query, nodeType, limit)
	if total == 0 {
		return mcp.NewToolResultText(fmt.Sprintf(
			"No nodes matched (query=%q, type=%q). Try a broader query, or list_flows "+
				"to see which node types exist.", query, nodeType,
		)), nil
	}
	out, err := json.MarshalIndent(matches, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding matches: %v", err)), nil
	}

	// Say so when the list was cut short: a bare list of 20 reads as "there are
	// exactly 20" and the model would stop looking.
	header := fmt.Sprintf("%d node(s) matched.", total)
	if total > len(matches) {
		header = fmt.Sprintf(
			"%d node(s) matched; showing the first %d. Raise limit or narrow the query to see the rest.",
			total, len(matches),
		)
	}
	return mcp.NewToolResultText(fmt.Sprintf("%s\n\n```json\n%s\n```", header, string(out))), nil
}

// handleGetFlow returns a single flow tab as JSON.

// handleGetFlow returns a single flow tab as JSON.
func (s *Server) handleGetFlow(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := flowIDArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	force := req.GetBool("force", false)
	slog.Debug("tool: get_flow", "id", id, "force", force)

	raw, err := s.nrClient.GetFlow(ctx, id)
	if err != nil {
		slog.Error("get_flow failed", "error", err, "id", id)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	if n := nodered.CountFlowNodes(raw); !force && n > s.listFlowsFullThreshold {
		return mcp.NewToolResultText(fmt.Sprintf(
			"This flow tab has %d nodes, above the limit of %d, and may exhaust the model context. "+
				"Use search_flows to find specific nodes, or pass force=true to retrieve the whole tab.",
			n, s.listFlowsFullThreshold,
		)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("```json\n%s\n```", prettyJSON(raw))), nil
}

// handleCreateFlow creates a new flow tab from a JSON document. The flow
// argument accepts either a JSON-encoded string OR a flow object directly;
// either shape is the right thing for an LLM that does not want to serialize
// a literal by hand.

// handleCreateFlow creates a new flow tab from a JSON document. The flow
// argument accepts either a JSON-encoded string OR a flow object directly;
// either shape is the right thing for an LLM that does not want to serialize
// a literal by hand.
func (s *Server) handleCreateFlow(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	raw, err := flowParam(req, "flow")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	flow, err := normalizeFlowDoc(raw, "", true)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: create_flow")

	created, err := s.nrClient.CreateFlow(ctx, flow)
	if err != nil {
		slog.Error("create_flow failed", "error", err)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	return mcp.NewToolResultText(fmt.Sprintf("Flow created.\n\n```json\n%s\n```", prettyJSON(created))), nil
}

// handleUpdateFlow replaces an existing flow tab with a new JSON document.
// The flow argument accepts either a JSON-encoded string or a flow object.

// handleUpdateFlow replaces an existing flow tab with a new JSON document.
// The flow argument accepts either a JSON-encoded string or a flow object.
func (s *Server) handleUpdateFlow(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := flowIDArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	raw, err := flowParam(req, "flow")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	flow, err := normalizeFlowDoc(raw, id, false)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: update_flow", "id", id)

	var diff nodered.FlowsDiff
	if isDryRun(req) {
		diff, err = s.nrClient.PreviewUpdateFlow(ctx, id, flow)
	} else {
		err = s.nrClient.UpdateFlow(ctx, id, flow)
	}
	if err != nil {
		if res, refused := configValidationResult(err,
			"Fix the references and update again. The tab you are writing is judged in "+
				"the context of the whole configuration, because a deployment installs "+
				"the whole configuration."); refused {
			return res, nil
		}
		slog.Error("update_flow failed", "error", err, "id", id)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	if isDryRun(req) {
		return dryRunResult(diff, "")
	}
	return mcp.NewToolResultText(fmt.Sprintf("Flow %q updated (a backup was taken first).", id)), nil
}

// handleAddNode appends one node to a flow tab. The node argument accepts
// either a JSON-encoded string or a node object directly.

// handleAddNode appends one node to a flow tab. The node argument accepts
// either a JSON-encoded string or a node object directly.
func (s *Server) handleAddNode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	flowID, err := req.RequireString("flow_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	node, err := nodeParam(req, "node")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: add_node", "flow_id", flowID)

	if err := s.nrClient.AddNode(ctx, flowID, node); err != nil {
		slog.Error("add_node failed", "error", err, "flow_id", flowID)
		return toolResultError(err, fmt.Sprintf("adding node: %v", err))
	}
	message := fmt.Sprintf("Node added to flow %q (a backup was taken first). ", flowID)
	var added struct {
		Wires [][]string `json:"wires"`
	}
	if json.Unmarshal(node, &added) == nil {
		for _, targets := range added.Wires {
			if len(targets) > 0 {
				return mcp.NewToolResultText(message + "The node was added with its wires."), nil
			}
		}
	}
	return mcp.NewToolResultText(message + "Wire it up with connect_nodes."), nil
}

// handleUpdateNode merges properties into one node.

// handleUpdateNode merges properties into one node.
func (s *Server) handleUpdateNode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	flowID, err := req.RequireString("flow_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	nodeID, err := req.RequireString("node_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	props, err := req.RequireString("properties")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: update_node", "flow_id", flowID, "node_id", nodeID)

	// Decoding into raw messages keeps each value exactly as supplied — an
	// integer stays an integer, a nested object keeps its own shape.
	var patch map[string]json.RawMessage
	if err := json.Unmarshal([]byte(props), &patch); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf(
			"properties must be a JSON object, e.g. {\"topic\":\"home/new\"}: %v", err,
		)), nil
	}

	if err := s.nrClient.UpdateNode(ctx, flowID, nodeID, patch); err != nil {
		slog.Error("update_node failed", "error", err, "flow_id", flowID, "node_id", nodeID)
		return toolResultError(err, fmt.Sprintf("updating node: %v", err))
	}
	keys := make([]string, 0, len(patch))
	for k := range patch {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return mcp.NewToolResultText(fmt.Sprintf(
		"Node %q updated: %s. Every other property was left untouched (a backup was taken first).",
		nodeID, strings.Join(keys, ", "),
	)), nil
}

// handleDeleteNode removes one node and every reference to it.
func (s *Server) handleDeleteNode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	flowID, err := req.RequireString("flow_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	nodeID, err := req.RequireString("node_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: delete_node", "flow_id", flowID, "node_id", nodeID)

	if err := s.nrClient.DeleteNode(ctx, flowID, nodeID); err != nil {
		slog.Error("delete_node failed", "error", err, "flow_id", flowID, "node_id", nodeID)
		return toolResultError(err, fmt.Sprintf("deleting node: %v", err))
	}
	return mcp.NewToolResultText(fmt.Sprintf(
		"Node %q deleted from flow %q, along with every reference to it (a backup was taken first).",
		nodeID, flowID,
	)), nil
}

// handleConnectNodes wires one node's output port to another node.
func (s *Server) handleConnectNodes(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	flowID, err := req.RequireString("flow_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	fromID, err := req.RequireString("from_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	toID, err := req.RequireString("to_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// A JSON number arrives as a float64: 1.5 used to be truncated to 1.
	port := req.GetFloat("port", 0)
	if port != math.Trunc(port) || port < 0 || port > 999 {
		return mcp.NewToolResultError(fmt.Sprintf("port %v must be a whole number from 0 to 999", port)), nil
	}
	if fromID == toID {
		return mcp.NewToolResultError("from_id and to_id must differ (wiring a node to itself creates an infinite message loop)"), nil
	}
	slog.Debug("tool: connect_nodes", "flow_id", flowID, "from", fromID, "port", port, "to", toID)

	if err := s.nrClient.ConnectNodes(ctx, flowID, fromID, int(port), toID); err != nil {
		if errors.Is(err, nodered.ErrWireExists) {
			// The edit stopped before the write: nothing was deployed and
			// no backup was taken (issue #448).
			return mcp.NewToolResultText(fmt.Sprintf(
				"Node %q output %d is already wired to %q; nothing was deployed and no backup was taken.", fromID, int(port), toID,
			)), nil
		}
		slog.Error("connect_nodes failed", "error", err, "flow_id", flowID)
		return toolResultError(err, fmt.Sprintf("connecting nodes: %v", err))
	}
	return mcp.NewToolResultText(fmt.Sprintf(
		"Wired %q output %d to %q (a backup was taken first).", fromID, int(port), toID,
	)), nil
}

// handleDeleteFlow deletes a flow tab and all its nodes.

// handleDeleteFlow deletes a flow tab and all its nodes.
func (s *Server) handleDeleteFlow(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := flowIDArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: delete_flow", "id", id)

	var diff nodered.FlowsDiff
	if isDryRun(req) {
		diff, err = s.nrClient.PreviewDeleteFlow(ctx, id)
	} else {
		err = s.nrClient.DeleteFlow(ctx, id)
	}
	if err != nil {
		slog.Error("delete_flow failed", "error", err, "id", id)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	if isDryRun(req) {
		return dryRunResult(diff, "\n\n"+backupRecoveryNotice)
	}
	return mcp.NewToolResultText(fmt.Sprintf("Flow %q deleted (a backup was taken first).", id) + "\n\n" + backupRecoveryNotice), nil
}

// handleValidateFlow runs structural checks and advisory semantic checks
// without contacting the runtime. Only structural issues affect ok.
func (s *Server) handleValidateFlow(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	raw, err := flowParam(req, "flow")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: validate_flow")

	mode := req.GetString("mode", "")
	if mode != "" && mode != "create" && mode != "update" {
		return mcp.NewToolResultError(fmt.Sprintf(`mode must be "create" or "update", got %q`, mode)), nil
	}
	args := req.GetArguments()
	_, hasID := args["id"]
	_, hasFlowID := args["flow_id"]
	id := ""
	if hasID || hasFlowID {
		if mode != "update" {
			return mcp.NewToolResultError(`id is read only with mode "update": pass mode "update" to check z against it`), nil
		}
		if id, err = flowIDArg(req); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}
	if mode == "update" && id == "" {
		var doc struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			id = doc.ID
		}
		if id == "" {
			return mcp.NewToolResultError(`mode "update" requires an id parameter or a top-level document id`), nil
		}
	}
	flow := nodered.RawFlow(raw)
	issues := nodered.ValidateFlowsMode(flow, mode, id)
	warnings := nodered.ValidateFlowSemantics(flow)
	resp := struct {
		OK       bool                  `json:"ok"`
		Issues   []nodered.FlowIssue   `json:"issues"`
		Warnings []nodered.FlowWarning `json:"warnings,omitempty"`
	}{
		OK:       len(issues) == 0,
		Issues:   issues,
		Warnings: warnings,
	}
	out, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding response: %v", err)), nil
	}

	summary := fmt.Sprintf("%d issue(s)", len(issues))
	if resp.OK {
		summary = "ok — 0 issues"
	}
	if len(warnings) != 0 {
		summary += fmt.Sprintf(", %d warning(s)", len(warnings))
	}
	if !resp.OK {
		summary += " found:"
	}
	return mcp.NewToolResultText(fmt.Sprintf("%s\n\n```json\n%s\n```", summary, out)), nil
}

// handleDisableFlow stops a flow tab from running without deleting it.

// handleDisableFlow stops a flow tab from running without deleting it.
func (s *Server) handleDisableFlow(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := flowIDArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: disable_flow", "id", id)

	if err := s.nrClient.SetFlowDisabled(ctx, id, true); err != nil {
		slog.Error("disable_flow failed", "error", err, "id", id)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	return mcp.NewToolResultText(fmt.Sprintf("Flow %q disabled (a backup was taken first).", id)), nil
}

// handleEnableFlow re-enables a previously disabled flow tab.

// handleEnableFlow re-enables a previously disabled flow tab.
func (s *Server) handleEnableFlow(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := flowIDArg(req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	slog.Debug("tool: enable_flow", "id", id)

	if err := s.nrClient.SetFlowDisabled(ctx, id, false); err != nil {
		slog.Error("enable_flow failed", "error", err, "id", id)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	return mcp.NewToolResultText(fmt.Sprintf("Flow %q enabled (a backup was taken first).", id)), nil
}

// handleInjectNode triggers an inject node, optionally with a custom
// message (issue #459: `msg`; `payload` is a deprecated shortcut for
// msg.payload).
//
// Both paths refuse anything that is not type:"inject" before any
// fire request (issues #43/#56, and #338 for the message path): the
// runtime's /inject/:id accepts other types and reports success
// without firing, so the operator would see a phantom success.
//
// The with-message path goes through InjectNodeWithBody (added by
// issue #52 for set_context) with the magic __user_inject_props__
// trigger that makes Node-RED forward the body to node.receive.
// The trigger's value is the inject's per-call prop override list;
// an empty array means "use this body as msg", which is what we
// want when the operator is commissioning a flow with a specific
// input. Whatever else the caller put in the message (topic,
// headers, custom keys) round-trips through as part of msg.
func (s *Server) handleInjectNode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if id == "" {
		// Reject before any HTTP call — the underlying InjectNode
		// refuses empty ids too, but doing it here keeps the
		// validation error surfaced before the disabled/lookup
		// checks (which would otherwise race to "node not found").
		return mcp.NewToolResultError("id is required"), nil
	}
	slog.Debug("tool: inject_node", "id", id)

	// Look at the args map directly so we can tell "key not present"
	// (no message supplied — original behaviour) from "key present
	// but empty" (caller passed a message that happens to encode to
	// an empty object). GetArguments returns the whole map; an
	// absent key means nil. Message validation is pure (no HTTP)
	// and runs first so a malformed message never reaches the
	// runtime.
	//
	// Issue #459: `msg` is the whole message. `payload` is still
	// accepted as a deprecated shortcut for msg.payload, so a caller
	// that only ever set the payload keeps working; when both are
	// given, msg wins.
	args := req.GetArguments()
	rawMsg, hasMsg := args["msg"]
	rawPayload, hasPayload := args["payload"]
	var message json.RawMessage
	switch {
	case hasMsg && rawMsg != nil:
		encoded, encErr := encodePayloadArg("msg", rawMsg)
		if encErr != nil {
			return mcp.NewToolResultError(encErr.Error()), nil
		}
		message = encoded
	case hasPayload && rawPayload != nil:
		encoded, encErr := encodePayloadArg("payload", rawPayload)
		if encErr != nil {
			return mcp.NewToolResultError(encErr.Error()), nil
		}
		message, encErr = json.Marshal(map[string]json.RawMessage{"payload": encoded})
		if encErr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("encoding payload: %v", encErr)), nil
		}
	}
	hasMessage := len(message) > 0

	// Version gate (issue #316). The guard is conditional on the
	// message being present: the no-message path is the original
	// behaviour and works on every supported NR, while the
	// __user_inject_props__ override only exists since 2.0.0
	// (issue #506). Gating only on hasMessage is what
	// preserves the no-message call on an old runtime (Decision
	// 1) while still placing the check before the disabled/lookup
	// probe (the issue's acceptance criterion that "no GET
	// /flows reaches the fixture on a refused call").
	//
	// ponytail: condition-on-message is the smallest structural
	// change that satisfies both constraints. A future audit
	// that wants the no-message path gated too (e.g. a feature
	// that lands later) can drop the conditional and the
	// no-message regression test will need to flip its expected
	// outcome.
	if hasMessage {
		// Issue #340: resolve the version here instead of reading a
		// cold cache, so the refusal lands on the first call. The
		// probe is read-only and sits above the lookup probe, so a
		// refused call still reaches nothing but GET /settings.
		if refuse, msg := RefuseForVersion("inject_node", s.resolveVersion(ctx)); refuse {
			return mcp.NewToolResultError(msg), nil
		}
	}

	// Reject disabled candidates before touching the wire. The
	// admin /inject/:id endpoint accepts the call regardless and
	// returns success — the runtime then silently drops the
	// message when the node or its tab is disabled. Issue #104
	// caught a model disabling a tab and then injecting a node
	// inside it: the fire "succeeded" while nothing happened
	// downstream. Look up the target so the operator sees a typed
	// error naming the actual cause.
	lookup, found, lookupErr := s.nrClient.LookupInjectTarget(ctx, id)
	if lookupErr != nil {
		slog.Error("inject_node lookup failed", "error", lookupErr, "id", id)
		return toolResultError(lookupErr, fmt.Sprintf("looking up node %q: %v", id, lookupErr))
	}
	if !found {
		return mcp.NewToolResultError(fmt.Sprintf("node %q not found in any tab", id)), nil
	}
	if lookup.Disabled {
		return mcp.NewToolResultError(fmt.Sprintf("node %q is disabled", id)), nil
	}
	if lookup.TabDisabled {
		return mcp.NewToolResultError(fmt.Sprintf("node %q is in a disabled tab", id)), nil
	}
	if lookup.Type != "inject" {
		return mcp.NewToolResultError(fmt.Sprintf("node %q is type %q, not \"inject\"; only inject nodes can be fired", id, lookup.Type)), nil
	}

	if !hasMessage {
		if err := s.nrClient.InjectNode(ctx, id); err != nil {
			slog.Error("inject_node failed", "error", err, "id", id)
			return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
		}
		return mcp.NewToolResultText(fmt.Sprintf("Inject node %q fired.", id)), nil
	}

	// Build the wire body. The trigger must come last so a caller
	// who literally put "__user_inject_props__" in their message
	// cannot shadow it (we overwrite, not merge).
	body := buildInjectPayloadBody(message)
	if err := s.nrClient.InjectNodeWithBody(ctx, id, body); err != nil {
		slog.Error("inject_node failed", "error", err, "id", id)
		return toolResultError(err, fmt.Sprintf("calling Node-RED: %v", err))
	}
	notice := ""
	if !s.nrClient.CachedNodeRedVersion().Known {
		notice = UnknownVersionNotice
	}
	return mcp.NewToolResultText(fmt.Sprintf("Inject node %q fired with msg.%s", id, notice)), nil
}

// encodePayloadArg normalises a msg or payload argument that arrived as
// either a JSON object (map[string]any) or a JSON-encoded string
// into a single json.RawMessage. Anything else is a caller mistake
// and gets a typed error naming the argument before the runtime is
// touched.
func encodePayloadArg(name string, v any) (json.RawMessage, error) {
	switch x := v.(type) {
	case string:
		raw := json.RawMessage(x)
		if !json.Valid(raw) {
			return nil, fmt.Errorf("%s must be a JSON object or a JSON-encoded string", name)
		}
		return raw, nil
	case map[string]any:
		out, err := json.Marshal(x)
		if err != nil {
			return nil, fmt.Errorf("encoding %s: %w", name, err)
		}
		return out, nil
	case []any:
		out, err := json.Marshal(x)
		if err != nil {
			return nil, fmt.Errorf("encoding %s: %w", name, err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s must be a JSON object or a JSON-encoded string", name)
	}
}

// decodePayloadObject decodes a payload into an object map.
//
// ok is false when the payload is not a JSON object: a scalar, an array,
// or the literal null — which decodes into a nil map without an error,
// and writing to a nil map panics.
func decodePayloadObject(payload json.RawMessage) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// buildInjectPayloadBody wraps a payload into the body shape
// Node-RED's /inject/:id handler expects. The trigger field
// name and value are documented on Client.InjectNodeWithBody.
func buildInjectPayloadBody(payload json.RawMessage) json.RawMessage {
	// {"<payload fields>", "__user_inject_props__":[]}
	m, ok := decodePayloadObject(payload)
	if !ok {
		// payload is a JSON scalar or array — or the literal null,
		// which decodes into a nil map without an error. It is wrapped
		// as a fresh object under "payload" so the caller's value
		// still reaches the inject's msg.
		wrapped, _ := json.Marshal(map[string]json.RawMessage{
			"payload":               payload,
			"__user_inject_props__": json.RawMessage(`[]`),
		})
		return wrapped
	}
	m["__user_inject_props__"] = json.RawMessage(`[]`)
	out, err := json.Marshal(m)
	if err != nil {
		// Marshal of a map that already parsed cleanly cannot
		// fail; fall back to the wrapped form so we still send
		// something usable.
		wrapped, _ := json.Marshal(map[string]json.RawMessage{
			"payload":               payload,
			"__user_inject_props__": json.RawMessage(`[]`),
		})
		return wrapped
	}
	return out
}

// handleListSubflows returns every subflow definition installed in
// the runtime, as a JSON array.
