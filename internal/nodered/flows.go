package nodered

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

// ListFlows returns the full active flow configuration exactly as the admin
// API returns it, as opaque JSON. The shape depends on the Node-RED API
// version negotiated: a bare array (v1) or a {"rev":..,"flows":[..]} envelope
// (v2). We keep it opaque so nothing is ever lost — callers that need to
// inspect it use FlowTabCount / FlowArray.
func (c *Client) ListFlows(ctx context.Context) (RawFlow, error) {
	var raw RawFlow
	if err := c.do(ctx, "GET", "/flows", nil, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// GetFlow returns a single flow tab by ID as opaque JSON.
//
// Node-RED only serves GET /flow/:id once the runtime has indexed the tab,
// which it does lazily when the editor opens it. Newly deployed tabs 404
// here even though they are present in GET /flows. When that happens we
// fall back to /flows and synthesize the nested shape ({id, label, nodes,
// configs}) from the flat array — the same shape the indexed endpoint
// returns — so the caller does not have to special-case the freshly-deployed
// state. If the id is not in /flows either, the original 404 is returned.
func (c *Client) GetFlow(ctx context.Context, id string) (RawFlow, error) {
	if id == "" {
		return nil, errors.New("flow id is required")
	}
	if err := checkPathSegment("flow id", id); err != nil {
		return nil, err
	}
	var raw RawFlow
	err := c.do(ctx, "GET", "/flow/"+id, nil, &raw)
	if err == nil {
		return raw, nil
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		return nil, err
	}
	// ponytail: single-tab fallback path; not worth a dedicated method.
	// Add one when /flows grows large enough that the filter is noticeable.
	flat, listErr := c.ListFlows(ctx)
	if listErr != nil {
		return nil, err
	}
	synth, ok := synthesizeFlowFromFlat(flat, id)
	if !ok {
		return nil, err
	}
	return synth, nil
}

// synthesizeFlowFromFlat rebuilds the nested tab doc ({id, label, nodes,
// configs}) for the tab with the given id out of a GET /flows array.
// Returns (nil, false) when no such tab exists in the array.
func synthesizeFlowFromFlat(flat RawFlow, id string) (RawFlow, bool) {
	items := FlowArray(flat)
	var tabRaw, nodeRaws, configRaws []json.RawMessage
	for _, item := range items {
		var meta struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Z    string `json:"z"`
		}
		if err := json.Unmarshal(item, &meta); err != nil {
			continue
		}
		switch {
		case meta.Type == "tab" && meta.ID == id:
			tabRaw = append(tabRaw, item)
		case meta.Z == id && meta.Type != "subflow":
			if hasCanvasCoords(item) {
				nodeRaws = append(nodeRaws, item)
			} else {
				configRaws = append(configRaws, item)
			}
		}
	}
	if len(tabRaw) == 0 {
		return nil, false
	}
	tab, ok := decodeTabElement(tabRaw[0])
	if !ok {
		return nil, false
	}
	// Drop the markers that belong to the flat shape, not the nested one.
	delete(tab, "type")
	delete(tab, "id")
	if nodeRaws == nil {
		nodeRaws = []json.RawMessage{}
	}
	nodesBytes, err := json.Marshal(nodeRaws)
	if err != nil {
		return nil, false
	}
	tab["nodes"] = nodesBytes
	if len(configRaws) > 0 {
		configsBytes, err := json.Marshal(configRaws)
		if err != nil {
			return nil, false
		}
		tab["configs"] = configsBytes
	}
	tab["id"] = json.RawMessage(strconv.Quote(id))
	out, err := json.Marshal(tab)
	if err != nil {
		return nil, false
	}
	return RawFlow(out), true
}

// decodeTabElement decodes the tab element of a flat flow array.
//
// ok is false when the element cannot be decoded into an object. The
// literal null is included: it decodes into a nil map without an error,
// and the writes in synthesizeFlowFromFlat would panic on it.
func decodeTabElement(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var tab map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tab); err != nil || tab == nil {
		return nil, false
	}
	return tab, true
}

// hasCanvasCoords reports whether the raw node carries x and y coordinates.
// Mirrors the split edit.go uses to file nodes into the right collection.
func hasCanvasCoords(raw json.RawMessage) bool {
	var probe struct {
		X json.RawMessage `json:"x"`
		Y json.RawMessage `json:"y"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	return len(probe.X) > 0 && len(probe.Y) > 0
}

// CreateFlow creates a new flow tab. The flow document is opaque JSON, sent
// verbatim; Node-RED assigns the ID and returns the created flow. Wires are
// validated first, then a backup of the current config is taken (fail-closed:
// no write if backup fails).
//
// The configured node policy is consulted first, so a document carrying a
// forbidden node type is refused before the runtime is contacted at all.
func (c *Client) CreateFlow(ctx context.Context, flow RawFlow) (RawFlow, error) {
	release, err := c.writeGuard(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := c.deniedNodeType(flow); err != nil {
		return nil, err
	}
	if err := validateFlowWires(flow); err != nil {
		return nil, err
	}
	// The snapshot read doubles as the configuration the new tab joins, so
	// its subflow instances are judged by the definitions they would run
	// before the backup is written.
	current, err := c.ListFlows(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup: fetching current flows: %w", err)
	}
	effective := FlowArray(current)
	if err := c.deniedSubflowInstance(flow, effective); err != nil {
		return nil, err
	}
	if err := c.validateRegisteredNodeTypes(ctx, flow, effective); err != nil {
		return nil, err
	}
	if _, err := c.saveFlowSnapshot(current); err != nil {
		return nil, err
	}
	var resp RawFlow
	if err := c.do(ctx, "POST", "/flow", flow, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// UpdateFlow replaces the contents of an existing flow tab. The flow document
// is opaque JSON. Its contents are replaced in the full configuration without
// moving the tab. Wires are validated first, then the revisioned configuration
// is backed up and deployed with API v2 (fail-closed, no conflict replay).
//
// Takes writeMu so concurrent mutations on the same client do not race.
// Callers that already hold the lock (e.g. editFlow) must call
// updateFlowLocked instead.
//
// The configured node policy is consulted first, so a document carrying a
// forbidden node type is refused before the runtime is contacted at all.
func (c *Client) UpdateFlow(ctx context.Context, id string, flow RawFlow) error {
	release, err := c.writeGuard(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := c.deniedNodeType(flow); err != nil {
		return err
	}
	return c.updateFlowLocked(ctx, id, flow)
}

// updateFlowLocked is UpdateFlow without taking writeMu. Internal helpers
// that already hold the lock call this; external callers use UpdateFlow.
func (c *Client) updateFlowLocked(ctx context.Context, id string, flow RawFlow) error {
	if id == "" {
		return errors.New("flow id is required")
	}
	if err := validateFlowWires(flow); err != nil {
		return err
	}
	// Issue #99: a node whose z references neither the owning tab nor
	// any existing node in this document is silently rewritten by Node-RED
	// to the owning tab id, losing the wire the model intended. The
	// create_flow path does not need this check — Node-RED assigns the
	// new tab id on POST and rewrites z to match — so the check lives
	// here, where the tab id is supplied by the caller, not after the
	// shared validateFlowWires used by both write paths.
	if err := validateZRefsInFlow(flow, id); err != nil {
		return err
	}
	return c.deployFlowUpdate(ctx, id, flow)
}

// DeleteFlow removes a flow tab and all its nodes. A backup of the current
// config is taken first (fail-closed) for structural recovery only. Deleted
// credentials require an external backup with its matching encryption key.
func (c *Client) DeleteFlow(ctx context.Context, id string) error {
	release, err := c.writeGuard(ctx)
	if err != nil {
		return err
	}
	defer release()
	if id == "" {
		return errors.New("flow id is required")
	}
	if err := checkPathSegment("flow id", id); err != nil {
		return err
	}
	if _, err := c.snapshotFlows(ctx); err != nil {
		return err
	}
	return c.do(ctx, "DELETE", "/flow/"+id, nil, nil)
}

// RestoreFlows overwrites the ENTIRE flow config with the contents of a
// previously saved backup (a full deployment). Because this replaces
// everything, it snapshots the current config first for structural recovery
// and only then deploys the backup. Neither snapshot includes the separate
// credential store or its encryption key; deleted credentials are not recovered.
//
// The backup is whatever GET /flows returned when it was taken (bare array or
// {rev,flows} envelope); we extract just the flow array and POST it as a bare
// array so the stale rev never triggers a 409 conflict.
//
// Issue #334: the backup is validated as the effective configuration it
// would install, before the snapshot and before the runtime is contacted.
// A backup taken from a runtime that carried a broken reference is refused
// here; RestoreFlowsUnchecked is the documented way to install it anyway.
func (c *Client) RestoreFlows(ctx context.Context, backup RawFlow) error {
	release, err := c.writeGuard(ctx)
	if err != nil {
		return err
	}
	defer release()
	arr := FlowArray(backup)
	if arr == nil {
		return errors.New("backup does not contain a recognizable flow array")
	}
	// A backup taken before the policy changed can hold a type that is
	// denied now, and restoring it would reintroduce the exact RCE path
	// the policy closes. The check happens before the snapshot, so a
	// rejected restore costs zero runtime requests — and before the
	// other rules, because a node type that is denied is a more urgent
	// thing to say than a wire that points nowhere.
	if err := c.deniedNodeTypeInFlows(arr); err != nil {
		return err
	}
	// Issue #334: the backup is judged as the configuration it would
	// install, with the same rules a full deployment is judged by — a
	// backup that carries no tab at all would leave the runtime with no
	// tabs, exactly as a tab-less deployment would.
	if len(arr) == 0 {
		return &FlowGuardError{Message: "backup does not contain any flow entry"}
	}
	if !hasTabEntry(arr) {
		return &FlowGuardError{Message: `backup must contain at least one element with type "tab"; received only non-tab entries`}
	}
	if err := validateEffectiveConfig(arr); err != nil {
		return err
	}
	return c.restoreFlowsLocked(ctx, arr)
}

// RestoreFlowsUnchecked restores a backup without validating its
// references.
//
// It is the recovery path for a backup that no longer validates: a
// configuration that was accepted by an older runtime, or one that was
// edited by hand, can carry a wire that points nowhere. The caller has to
// ask for this explicitly — nothing reaches this method by accident — and
// the deployment still carries the usual snapshot, so the state being
// replaced can be recovered.
func (c *Client) RestoreFlowsUnchecked(ctx context.Context, backup RawFlow) error {
	release, err := c.writeGuard(ctx)
	if err != nil {
		return err
	}
	defer release()
	arr := FlowArray(backup)
	if arr == nil {
		return errors.New("backup does not contain a recognizable flow array")
	}
	// The node-type policy is not skipped by the unchecked path: it is a
	// security policy, not a rule about the references of the backup.
	if err := c.deniedNodeTypeInFlows(arr); err != nil {
		return err
	}
	// Neither is the tab rule. A backup with no tab at all would leave
	// the runtime with no tabs — or with nothing at all — and that is
	// not a reference problem: it is what the deployment would do to the
	// runtime, and no reference validation can undo it.
	if len(arr) == 0 {
		return &FlowGuardError{Message: "backup does not contain any flow entry"}
	}
	if !hasTabEntry(arr) {
		return &FlowGuardError{Message: `backup must contain at least one element with type "tab"; received only non-tab entries`}
	}
	if err := validateFunctionSyntaxInFlows(arr); err != nil {
		return err
	}
	return c.restoreFlowsLocked(ctx, arr)
}

// restoreFlowsLocked deploys a flow array as a full configuration. The
// caller holds the write lock.
//
// The budget is the one a full deployment gets (SettingsStateTimeout), the
// same one set_flows uses: a restore is the same POST /flows, so it must
// not be cut short where a deploy is not (issue #339).
func (c *Client) restoreFlowsLocked(ctx context.Context, arr []json.RawMessage) error {
	body, err := json.Marshal(arr)
	if err != nil {
		return fmt.Errorf("re-encoding backup: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, SettingsStateTimeout)
	defer cancel()
	if _, err := c.snapshotFlows(ctx); err != nil {
		return err
	}
	return c.do(ctx, "POST", "/flows", json.RawMessage(body), nil, func(r *http.Request) {
		r.Header.Set("Node-RED-Deployment-Type", "full")
	})
}

// InjectNode fires the trigger on a node of type "inject" by calling
// POST /inject/:id. This does not change persisted config, so no backup.
//
// Guard: Node-RED's /inject/:id endpoint only acts on type "inject".
// Other node types (comment, debug, link-in) accept the call silently
// and return success without firing anything — the audit of v0.5.12
// (28 Jul 2026) caught exactly this on a comment node. We look up the
// node's type via GET /flows first and refuse if it is not "inject",
// so the operator sees a typed error naming the actual type instead
// of a phantom success.
func (c *Client) InjectNode(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("inject node id is required")
	}
	if err := checkPathSegment("inject node id", id); err != nil {
		return err
	}
	nodeType, ok, err := c.nodeType(ctx, id)
	if err != nil {
		// Lookup failed (network, parsing, runtime). Surface the
		// lookup error rather than silently firing on a node whose
		// type we could not verify — better to fail loud than to
		// repeat the v0.5.12 false-positive.
		return fmt.Errorf("verifying inject node type: %w", err)
	}
	if !ok {
		// No such node. Pass through to /inject/:id so the runtime's
		// 404 distinguishes "missing" from "wrong type" for the
		// operator (matches the audit's observation that the HTTP
		// path already returns 404 on unknown ids).
		return c.do(ctx, "POST", "/inject/"+id, nil, nil)
	}
	if nodeType != "inject" {
		return fmt.Errorf("node %q is type %q, not \"inject\"; only inject nodes can be fired", id, nodeType)
	}
	return c.do(ctx, "POST", "/inject/"+id, nil, nil)
}

// InjectNodeWithBody fires the trigger on an inject node by calling
// POST /inject/:id with a JSON body. Unlike InjectNode, it does NOT
// re-verify the node's type — the caller is expected to know the type
// (used for the MCP-managed context helper, which is a fixed shape).
//
// The handler at /inject/:id (Node-RED 2.0.0 and later) forwards the body to
// node.receive(body) ONLY when the body carries the special
// "__user_inject_props__" field. Without that field the body is
// silently discarded and the inject fires with its configured
// properties only. Callers that want the body to become the inject's
// msg (so a downstream function node can read it) MUST include
// "__user_inject_props__": [] (or any array) in the body — the value
// is the inject's per-call prop override, and an empty array makes
// the inject pass msg through unchanged.
func (c *Client) InjectNodeWithBody(ctx context.Context, id string, body json.RawMessage) error {
	if id == "" {
		return errors.New("inject node id is required")
	}
	if err := checkPathSegment("inject node id", id); err != nil {
		return err
	}
	if len(body) == 0 {
		return errors.New("inject body is required when using InjectNodeWithBody")
	}
	return c.do(ctx, "POST", "/inject/"+id, body, nil)
}

// nodeType returns the Node-RED type ("inject", "comment", "debug",
// ...) for the node with the given id, plus a boolean for "node
// found". The boolean lets the caller distinguish "missing" (false)
// from "found but not what you wanted" (true, type != expected).
//
// It walks the GET /flows document — same path SearchFlows uses for
// its id-agnostic scan — rather than reading one tab. A node's type
// can be queried cheaply this way, and the result is independent of
// which tab the node lives in. Cost: one extra HTTP GET per
// inject_node call. The audit did not flag latency as a problem, so
// we keep the simple uncached path; cache if a future audit does.
func (c *Client) nodeType(ctx context.Context, id string) (string, bool, error) {
	raw, err := c.ListFlows(ctx)
	if err != nil {
		return "", false, err
	}
	for _, item := range FlowArray(raw) {
		var m nodeMeta
		if json.Unmarshal(item, &m) != nil {
			continue
		}
		if m.Type == "tab" || m.Type == "subflow" {
			continue
		}
		if m.ID == id {
			return m.Type, true, nil
		}
	}
	return "", false, nil
}

// InjectLookup is the disabled-relevant subset of a node plus the
// disabled flag of its owning tab (if any). It is the answer to
// "could the runtime fire this?" — the admin /inject/:id endpoint
// always says yes, but the runtime silently drops the message when
// the node or its tab is disabled. The MCP uses this to surface that
// case as a typed error instead of letting the operator see a
// phantom success.
type InjectLookup struct {
	Type        string
	Disabled    bool
	HasTab      bool
	TabDisabled bool
}

// LookupInjectTarget walks GET /flows and returns the disabled flags
// for the node with the given id and the tab that owns it. The
// boolean return is "node found" — true even for nodes whose tab is
// missing (HasTab=false), so a config node is distinguishable from a
// genuine miss.
//
// A failed HTTP call returns (zero, false, err). A successful call
// for an unknown id returns (zero, false, nil) — the operator sees
// the call surface as "not found", not as a transport error.
//
// Cost: one GET /flows. InjectNode already pays one for its own
// type check (the audit of #43 set that path), so the helper makes
// each inject_node call do two GETs. Acceptable for a non-hot-path
// tool; cache if a future audit flags latency.
func (c *Client) LookupInjectTarget(ctx context.Context, id string) (InjectLookup, bool, error) {
	raw, err := c.ListFlows(ctx)
	if err != nil {
		return InjectLookup{}, false, fmt.Errorf("looking up inject target %q: %w", id, err)
	}
	items := FlowArray(raw)
	byID, _, _ := containers(items)
	for _, item := range items {
		var m nodeMeta
		if json.Unmarshal(item, &m) != nil {
			continue
		}
		if m.Type == "tab" || m.Type == "subflow" {
			continue
		}
		if m.ID != id {
			continue
		}
		lookup := InjectLookup{Type: m.Type, Disabled: m.Disabled}
		if owner, ok := byID[m.Z]; ok {
			lookup.HasTab = true
			lookup.TabDisabled = owner.Disabled
		}
		return lookup, true, nil
	}
	return InjectLookup{}, false, nil
}

// NodeExists reports whether a node or flow-tab with the given id appears
// anywhere in the current deployment. It calls ListFlows and scans the flat
// array returned. Returns (false, nil) for an unknown id (not a transport
// error); (false, err) when the HTTP call itself fails.
//
// Used by handleGetContext to distinguish "id not found" (user typo) from
// "id exists but has no context stored" (legitimate empty answer).
func (c *Client) NodeExists(ctx context.Context, id string) (bool, error) {
	raw, err := c.ListFlows(ctx)
	if err != nil {
		return false, err
	}
	for _, item := range FlowArray(raw) {
		var m struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(item, &m) == nil && m.ID == id {
			return true, nil
		}
	}
	return false, nil
}

// FlowTabCount returns how many flow tabs (objects with "type":"tab") appear
// in a raw GET /flows response. It tolerates both the bare-array (API v1) and
// the {"flows":[...]} envelope (API v2). Returns 0 on any parse failure.
func FlowTabCount(raw RawFlow) int {
	n := 0
	for _, item := range FlowArray(raw) {
		var meta struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &meta) == nil && meta.Type == "tab" {
			n++
		}
	}
	return n
}

// SetFlowDisabled flips the "disabled" flag on an existing flow tab. The
// write goes through the same editFlow read-modify-write path as the
// granular node tools, so the same guardrails apply (wire validation,
// snapshot backup, write-mutex). The only field changed on the document
// is "disabled"; every other byte — including nodes, configs, env, and
// unknown fields — round-trips untouched.
//
// Setting disabled=true stops the tab from running; the runtime still
// holds the parsed flow in memory, so flipping it back to false does not
// require a deploy. Node-RED's editor exposes the same toggle as the
// checkbox next to each tab in the sidebar.
func (c *Client) SetFlowDisabled(ctx context.Context, id string, disabled bool) error {
	if err := checkPathSegment("flow id", id); err != nil {
		return err
	}
	return c.editFlow(ctx, id, flowEditTarget{watch: []string{id}}, func(f RawFlow, _ []json.RawMessage) (RawFlow, error) {
		return SetDisabledInFlow(f, disabled)
	})
}

// SetDisabledInFlow flips the "disabled" key on a flow document, returning
// the updated document. The document must be a single tab (the shape used
// by POST /flow and PUT /flow/:id).
//
// The "disabled" key is encoded as JSON `true` or `false`. The output is
// always explicit: writing the empty/default value is not free — an operator
// who toggles the flag once does not want a stray schema change later.
func SetDisabledInFlow(flow RawFlow, disabled bool) (RawFlow, error) {
	doc, err := decodeFlow(flow)
	if err != nil {
		return nil, err
	}
	if doc.Extra == nil {
		doc.Extra = map[string]json.RawMessage{}
	}
	encoded, err := json.Marshal(disabled)
	if err != nil {
		return nil, fmt.Errorf("encoding disabled flag: %w", err)
	}
	doc.Extra["disabled"] = encoded
	return doc.encode()
}

// validateFlowWires is the write-path guard: it returns the first structural
// issue that would cause the runtime to behave unexpectedly, so the write
// is refused up front. The full list of issues is reported by ValidateFlow
// for callers that want to show every problem at once (the validate_flow
// tool). Both share the same underlying rules — only the output shape
// differs.
//
// A document the runtime cannot parse at all is also refused; the prior
// implementation returned that error directly from json.Unmarshal.
func validateFlowWires(raw RawFlow) error {
	return validateFlowWiresMode(raw, true)
}

func validateFlowWiresWithoutFunctionSyntax(raw RawFlow) error {
	return validateFlowWiresMode(raw, false)
}

func validateFlowWiresMode(raw RawFlow, checkFunctionSyntax bool) error {
	issues := validateFlow(raw, checkFunctionSyntax)
	for _, issue := range issues {
		if issue.Kind == IssueFunctionSyntax && !checkFunctionSyntax {
			continue
		}
		switch issue.Kind {
		case IssueDanglingWire:
			return &FlowGuardError{Message: fmt.Sprintf("node %q wires to unknown node %q", issue.NodeID, issue.Target)}
		case "invalid_document":
			return &FlowGuardError{Message: issue.Message}
		case IssueInvalidWires:
			// A node with a malformed wires field would be written to the
			// runtime and then break every subsequent edit through the MCP.
			// Refuse the write up front, echoing the node id and the
			// actual JSON shape so the operator can fix it.
			return &FlowGuardError{Message: issue.Message}
		case IssueInvalidLinks:
			// The runtime iterates the links field of a link node when it
			// parses the configuration, so a value that is not an array
			// stops the deploy with a TypeError.
			return &FlowGuardError{Message: issue.Message}
		case IssueFunctionSyntax:
			return &FlowGuardError{Message: issue.Message}
		case IssueMissingType:
			// A node type the runtime cannot resolve stops every flow
			// until it is registered (issue #336); AddNode refuses the
			// same node.
			return &FlowGuardError{Message: issue.Message}
		}
	}
	return nil
}

// validateZRefsInFlow walks every node in flow and refuses the write
// when any node's z references neither tabID nor any existing node in
// the document. Node-RED silently rewrites a bad z to the owning tab id
// on PUT, which loses the wire the model intended (issue #99). The check
// runs only on update_flow / update_node — create_flow does not need it
// because Node-RED assigns the new tab id and rewrites z to match on POST.
func validateZRefsInFlow(flow RawFlow, tabID string) error {
	doc, err := decodeFlow(flow)
	if err != nil {
		return err
	}
	for _, node := range append(append([]map[string]json.RawMessage{}, doc.Nodes...), doc.Configs...) {
		z := stringField(node, "z")
		if z == "" {
			continue
		}
		if z == tabID {
			continue
		}
		if doc.exists(z) {
			continue
		}
		return &FlowGuardError{Message: badZMessage(nodeID(node), z)}
	}
	return nil
}

// FlowArray pulls the flat list of flow objects out of a GET /flows
// response regardless of API-version envelope. Returns nil if neither shape
// parses. Exported (issue #311) so the MCP layer can inspect a backup with
// the SAME extractor the client deploys it with — a second envelope check
// here would let a shape through that RestoreFlows accepts.
func FlowArray(raw RawFlow) []json.RawMessage {
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	var env struct {
		Flows []json.RawMessage `json:"flows"`
	}
	if json.Unmarshal(raw, &env) == nil {
		return env.Flows
	}
	return nil
}
