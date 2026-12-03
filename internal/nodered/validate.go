package nodered

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Structural checks over a single flow tab document.
//
// validate_flow runs these against an in-memory document the MCP has not yet
// written to the runtime, so a "would this break?" answer costs zero HTTP and
// zero state. Each issue is one small thing an operator can fix; the caller
// (the MCP tool) formats them as a list, the model reads the list, and the
// next edit avoids the same mistakes.
//
// The checks duplicate what AddNode / UpdateNode / ConnectNodes already refuse
// on the write path; that is deliberate — the whole point is to surface the
// rejection BEFORE the write, not to invent new rules. Anything a write would
// accept must be reported as a non-issue here.

// These update-only checks run on merged properties before deployment. Check
// fields the patch affects so unrelated edits can still repair legacy flows.
func validateUpdatedGroup(doc *flowDoc, node, patch map[string]json.RawMessage) error {
	if raw, changed := patch["g"]; changed {
		var group string
		if err := json.Unmarshal(raw, &group); err != nil {
			return fmt.Errorf("node %q: g must be a group ID or null", nodeID(node))
		}
		if group != "" {
			collection, i, found := doc.locate(group)
			if !found || nodeType((*collection)[i]) != "group" {
				return fmt.Errorf("node %q references unknown group %q in g", nodeID(node), group)
			}
		}
	}
	if nodeType(node) == "group" && (patch["nodes"] != nil || patch["type"] != nil) {
		return validateUpdatedRefList(node, "nodes", "member", doc.exists)
	}
	return nil
}

func validateUpdatedLinks(node, patch map[string]json.RawMessage, flows []json.RawMessage) error {
	if patch["links"] == nil && patch["type"] == nil {
		return nil
	}
	switch nodeType(node) {
	case "link in", "link out", "link call":
		// Unlike group membership, links can point outside the edited tab.
		index, err := indexFlowEntries(flows)
		if err != nil {
			return err
		}
		return validateUpdatedRefList(node, "links", "link target", func(id string) bool {
			return index[id] != nil
		})
	}
	return nil
}

func validateUpdatedRefList(node map[string]json.RawMessage, field, kind string, exists func(string) bool) error {
	raw := node[field]
	if raw == nil {
		return nil
	}
	var refs []string
	if err := json.Unmarshal(raw, &refs); err != nil {
		return fmt.Errorf("node %q: %s must be an array of IDs or null", nodeID(node), field)
	}
	for _, ref := range refs {
		if !exists(ref) {
			return fmt.Errorf("node %q references unknown %s %q in %s", nodeID(node), kind, ref, field)
		}
	}
	return nil
}

func validateUpdatedOutputWires(node, patch map[string]json.RawMessage) error {
	if patch["outputs"] == nil && patch["wires"] == nil && patch["rules"] == nil && patch["type"] == nil {
		return nil
	}
	if linkOutOwnsWires(node) {
		return nil
	}
	count, known := declaredOutputs(semanticNode{nodeID(node), nodeType(node), node})
	if !known && patch["outputs"] != nil {
		// Other node types can explicitly declare an output count as well.
		raw := node["outputs"]
		value, ok := rawString(raw)
		if !ok {
			value = strings.TrimSpace(string(raw))
		}
		var err error
		count, err = strconv.Atoi(value)
		known = err == nil && count >= 0
	}
	if !known {
		return nil
	}
	wires, err := decodeWires(node)
	if err != nil {
		return err
	}
	var wiredPorts []int
	for port, targets := range wires {
		if port >= count && len(targets) != 0 {
			wiredPorts = append(wiredPorts, port)
		}
	}
	if len(wiredPorts) != 0 {
		return fmt.Errorf("node %q has %d output(s); ports %v still have wires", nodeID(node), count, wiredPorts)
	}
	return nil
}

// FlowIssueKind classifies a structural problem found in a flow document.
type FlowIssueKind string

const (
	// IssueMissingID is a node with no "id" field. Wires reference nodes by id,
	// so an id-less node is unreachable from anywhere — typical of an LLM that
	// emitted a partial node object.
	IssueMissingID FlowIssueKind = "missing_id"
	// IssueDuplicateID is two nodes in the same tab sharing an id. Node-RED
	// accepts the duplicate and then dispatches based on ordering, which is a
	// bug that surfaces far from its cause.
	IssueDuplicateID FlowIssueKind = "duplicate_id"
	// IssueMissingXY is a node without canvas coordinates. Node-RED files such
	// a node in the configs collection, where it is never deployed — the flow
	// looks fine and does nothing.
	IssueMissingXY FlowIssueKind = "missing_xy"
	// IssueDanglingWire is a wire whose target id does not resolve to any
	// node in the same document. Node-RED accepts these in silence and the
	// flow simply never delivers to the missing endpoint.
	IssueDanglingWire FlowIssueKind = "dangling_wire"
	// IssueInvalidWires is a node whose "wires" field is not the shape
	// Node-RED expects (an array of arrays of target ids). Common when an
	// LLM hands back a single string or a number. The previous validator
	// silently skipped such nodes, which let the corruption be written to
	// the runtime and break every later edit through the MCP.
	IssueInvalidWires FlowIssueKind = "invalid_wires"
	// IssueBadZ is a node whose "z" field references neither the owning
	// tab nor any existing node in this document. Node-RED silently
	// rewrites a bad z to the owning tab id, which loses the wire the
	// model intended (issue #99). Reported on the validate_flow tool and
	// rejected by validateFlowWires so update_flow / set_flows fail loud.
	IssueBadZ FlowIssueKind = "bad_z"
	// IssueMissingType is a node whose "type" is absent, null or empty. The runtime files it under a node type it cannot
	// resolve, and a runtime with a missing node type refuses to start
	// the flows at all (issue #336).
	IssueMissingType    FlowIssueKind = "missing_type"
	IssueFunctionSyntax FlowIssueKind = "function_syntax"
	// IssueImpossibleWire is a wire that can never carry a message: its
	// source has no outputs, its target has no inputs, or either end is a
	// config node. connect_nodes refuses to create one (issue #448). The
	// deployment paths keep accepting a configuration that already carries
	// one, so the write guards do not refuse this kind.
	IssueImpossibleWire FlowIssueKind = "impossible_wire"
)

// FlowGuardError is a refusal by the client-side guard of a flow
// document: the runtime was never contacted.
//
// The message is the one the write path has always produced, so the
// operator-facing text does not change. The type is what lets the MCP
// layer say that the write was stopped before anything was sent, and it
// is what the subflow write path returns (issue #334) so a subflow
// definition is refused by the same rules as a tab.
type FlowGuardError struct {
	Message string
}

// Error returns the guard's message.
func (e *FlowGuardError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// FlowIssue describes one structural problem in a flow document. NodeID is the
// id of the offending node when one exists; "" for a document-level issue.
// Target is set on IssueDanglingWire to the unresolved wire target id, so
// callers do not have to re-parse Message to recover the data they need.
// Message is the operator-facing explanation, suitable for surfacing verbatim.
type FlowIssue struct {
	Kind    FlowIssueKind `json:"kind"`
	NodeID  string        `json:"nodeId,omitempty"`
	Target  string        `json:"target,omitempty"`
	Message string        `json:"message"`
}

// ValidateFlow returns every structural issue it finds in a flow document,
// in document order. The empty slice means "this is safe to write". The
// function never errors on the document itself; a malformed document is
// reported as a single document-level issue and whatever else can be collected.
//
// The function is read-only: it takes the same RawFlow bytes the write path
// takes, walks them once, and returns. Reuses the existing decodeFlow /
// locate / hasCanvasPosition helpers so the rules stay in lock-step with the
// write-path guards.
//
// Note on x/y: only nodes in the "nodes" collection (those carrying canvas
// coordinates) are required to have x/y. Nodes in "configs" deliberately
// lack them — that is how Node-RED decides between the two collections in
// the first place. Flagging a config node as missing_xy would mark every
// real-world tab as broken, so the check is scoped to nodes.
func ValidateFlow(flow RawFlow) []FlowIssue { return validateFlow(flow, true) }

func validateFlow(flow RawFlow, checkFunctionSyntax bool) []FlowIssue {
	return validateFlowMode(flow, checkFunctionSyntax, "", "")
}

func validateFlowMode(flow RawFlow, checkFunctionSyntax bool, mode, tabID string) []FlowIssue {
	doc, err := decodeFlow(flow)
	if err != nil {
		return []FlowIssue{{
			Kind:    "invalid_document",
			Message: err.Error(),
		}}
	}

	var issues []FlowIssue
	// seen[id] = true once a node has been recorded. The first occurrence
	// is accepted silently; the second trips IssueDuplicateID. Both
	// collections contribute to "seen" so a config and a canvas node cannot
	// share an id either.
	seen := make(map[string]bool, len(doc.Nodes)+len(doc.Configs))

	for _, node := range doc.Nodes {
		issues = append(issues, nodeIssues(node, doc, seen, true, checkFunctionSyntax, mode, tabID)...)
	}
	for _, node := range doc.Configs {
		issues = append(issues, nodeIssues(node, doc, seen, false, checkFunctionSyntax, mode, tabID)...)
	}

	// Wires are validated against the union of both collections.
	ids := make(map[string]bool, len(seen))
	for id := range seen {
		ids[id] = true
	}
	issues = append(issues, validateWires(doc.Nodes, doc.Configs, ids)...)
	issues = append(issues, validateWireEndpoints(doc)...)
	issues = append(issues, validateLinkShapes(doc.Nodes, doc.Configs)...)

	if issues == nil {
		issues = []FlowIssue{}
	}
	return issues
}

// nodeIssues runs the per-node rules over one node of a tab document.
func nodeIssues(node map[string]json.RawMessage, doc *flowDoc, seen map[string]bool, requireXY, checkFunctionSyntax bool, mode, tabID string) []FlowIssue {
	var issues []FlowIssue
	if issue := checkNode(node, seen, requireXY); issue != nil {
		issues = append(issues, *issue)
	}
	if raw, ok := node["type"]; typeMissing(raw, ok) {
		issues = append(issues, missingTypeIssue(nodeID(node)))
	}
	if issue := checkZRef(node, doc, mode, tabID); issue != nil {
		issues = append(issues, *issue)
	}
	if checkFunctionSyntax {
		issues = append(issues, validateFunctionNode(node)...)
	}
	return issues
}

// typeMissing reports whether a node's type field names no node type: it
// is absent, null, or empty once the runtime coerces it with String().
// A non-string value that coerces to a type name (["inject"]) is left to
// the runtime, which resolves it like the string.
func typeMissing(raw json.RawMessage, present bool) bool {
	if !present || strings.TrimSpace(string(raw)) == "null" {
		return true
	}
	typ, ok := jsTypeString(raw)
	return !ok || typ == ""
}

// missingTypeIssue builds the issue for a node without a usable type.
func missingTypeIssue(id string) FlowIssue {
	const symptom = "the runtime cannot resolve the node type and refuses to start the flows until it is registered"
	if id == "" {
		return FlowIssue{Kind: IssueMissingType, Message: "a node has no type (absent, null or empty); " + symptom}
	}
	return FlowIssue{Kind: IssueMissingType, NodeID: id, Message: fmt.Sprintf("node %q has no type (absent, null or empty); %s", id, symptom)}
}

// checkNode returns the first issue found in node, or nil. Records the id
// in seen so the duplicate check has the picture of the document by the time
// it runs. requireXY controls whether a missing x/y is reported — true for
// canvas nodes (those that must carry canvas coordinates), false for config
// nodes (which deliberately lack them).
func checkNode(node map[string]json.RawMessage, seen map[string]bool, requireXY bool) *FlowIssue {
	id := nodeID(node)
	if id == "" {
		return &FlowIssue{
			Kind:    IssueMissingID,
			Message: "a node has no id; wires reference nodes by id and an id-less node is unreachable",
		}
	}
	if seen[id] {
		return &FlowIssue{
			Kind:    IssueDuplicateID,
			NodeID:  id,
			Message: "two nodes share id \"" + id + "\" — Node-RED accepts the duplicate and dispatches based on ordering, which produces a flow whose behaviour depends on which copy arrives first",
		}
	}
	seen[id] = true

	if requireXY && !hasCanvasPosition(node) {
		return &FlowIssue{
			Kind:    IssueMissingXY,
			NodeID:  id,
			Message: "node has no x/y canvas coordinates; Node-RED files it into configs and the runtime will not deploy it (a typical inject node carries x:140,y:140)",
		}
	}
	return nil
}

func wireDanglingMessage(src string, port int, tgt string) string {
	if src == "" {
		return "a wire on port " + strconv.Itoa(port) + " targets unknown node \"" + tgt + "\""
	}
	return "node \"" + src + "\" wires port " + strconv.Itoa(port) + " to unknown node \"" + tgt + "\"; Node-RED accepts dangling wires silently and the flow never delivers to that endpoint"
}

// validateWires walks every node in nodes+configs, reports wires whose
// shape decodeWires rejects (IssueInvalidWires) and wires that point at
// ids absent from the union of both collections (IssueDanglingWire).
// Returns the list of issues; never nil. Extracted from ValidateFlow
// so each function stays under the complexity-15 threshold (issue #73).
func validateWires(nodes, configs []map[string]json.RawMessage, ids map[string]bool) []FlowIssue {
	var issues []FlowIssue
	for _, collection := range [][]map[string]json.RawMessage{nodes, configs} {
		for _, node := range collection {
			rawWires, ok := node["wires"]
			if !ok {
				continue
			}
			// The runtime owns the wires of a link out that carries a
			// "links" array: it recomputes them from the links, so what
			// the file carries is a value the runtime overwrites, not a
			// dangling wire.
			if linkOutOwnsWires(node) {
				continue
			}
			wires, err := decodeWires(node)
			if err != nil {
				// decodeWires refused the shape (e.g. wires is a JSON
				// string instead of an array of arrays). Surfacing the
				// problem here is the whole point of validate_flow:
				// the previous behaviour was a silent `continue`, which
				// let the corrupted node be written and broke every
				// later edit.
				id := nodeID(node)
				issues = append(issues, FlowIssue{
					Kind:    IssueInvalidWires,
					NodeID:  id,
					Message: invalidWiresMessage(id, rawWires),
				})
				continue
			}
			if wires == nil {
				continue
			}
			src := nodeID(node)
			for port, targets := range wires {
				for _, tgt := range targets {
					if !ids[tgt] {
						issues = append(issues, FlowIssue{
							Kind:    IssueDanglingWire,
							NodeID:  src,
							Target:  tgt,
							Message: wireDanglingMessage(src, port, tgt),
						})
					}
				}
			}
		}
	}
	return issues
}

// linkOutOwnsWires reports whether the runtime recomputes the wires of this
// node.
//
// The runtime owns the wires of a "link out" node: when the node carries a
// "links" array, parseConfig replaces its wires with the link targets
// (@node-red/runtime/lib/flows/util.js). A wire of a link out that points
// nowhere is a value the runtime overwrites, not a dangling wire, and
// checking it would refuse legitimate link topologies.
//
// The test is the runtime's: it checks the field for truthiness, so a
// "links" field of null (or of any other falsy value) leaves the wires
// alone and they are checked like any other node's.
func linkOutOwnsWires(node map[string]json.RawMessage) bool {
	typ, ok := rawString(node["type"])
	if !ok || typ != "link out" {
		return false
	}
	links, ok := node["links"]
	if !ok || !jsTruthy(links) {
		return false
	}
	_, hasWires := node["wires"]
	return hasWires
}

// validateWireEndpoints reports every wire that can never carry a message
// (IssueImpossibleWire): its source has no outputs, its target has no
// inputs, or either end is a config node. connect_nodes refuses to create
// such a wire, so validate_flow must not call the document clean while one
// is there (issue #448). A dangling target is validateWires' to report, and
// the wires of a link out that carries links are the runtime's to
// recompute, so both are skipped here.
func validateWireEndpoints(doc *flowDoc) []FlowIssue {
	type end struct {
		node     map[string]json.RawMessage
		isConfig bool
	}
	ends := make(map[string]end, len(doc.Nodes)+len(doc.Configs))
	for i, collection := range [][]map[string]json.RawMessage{doc.Nodes, doc.Configs} {
		for _, node := range collection {
			ends[nodeID(node)] = end{node, i == 1}
		}
	}
	var issues []FlowIssue
	for i, collection := range [][]map[string]json.RawMessage{doc.Nodes, doc.Configs} {
		for _, node := range collection {
			if linkOutOwnsWires(node) {
				continue
			}
			wires, err := decodeWires(node)
			if err != nil || wires == nil {
				continue // validateWires reports the shape.
			}
			src := nodeID(node)
			for port, targets := range wires {
				for _, tgt := range targets {
					e, ok := ends[tgt]
					if !ok {
						continue
					}
					if why := wireEndpointProblem(node, e.node, i == 1, e.isConfig); why != "" {
						issues = append(issues, FlowIssue{
							Kind:    IssueImpossibleWire,
							NodeID:  src,
							Target:  tgt,
							Message: fmt.Sprintf("node %q wires port %d to %q; %s", src, port, tgt, why),
						})
					}
				}
			}
		}
	}
	return issues
}

// validateLinkShapes reports the link nodes whose "links" field is not an
// array. The runtime iterates that field with forEach when it parses the
// configuration (@node-red/runtime/lib/flows/util.js, parseConfig), so a
// truthy value that is not an array stops the deploy with a TypeError —
// "n.links.forEach is not a function" — and the runtime answers the
// deployment with a 400.
//
// The runtime tests the field for truthiness, so a null (or any other
// falsy value) leaves the node alone and is not an issue.
func validateLinkShapes(nodes, configs []map[string]json.RawMessage) []FlowIssue {
	var issues []FlowIssue
	for _, collection := range [][]map[string]json.RawMessage{nodes, configs} {
		for _, node := range collection {
			typ := stringField(node, "type")
			if typ != "link in" && typ != "link out" {
				continue
			}
			raw, ok := node["links"]
			if !ok || !jsTruthy(raw) {
				continue
			}
			var arr []json.RawMessage
			if err := json.Unmarshal(raw, &arr); err == nil {
				continue
			}
			id := nodeID(node)
			issues = append(issues, FlowIssue{
				Kind:    IssueInvalidLinks,
				NodeID:  id,
				Message: fmt.Sprintf("node %q is a link node whose links field is not an array; the runtime iterates that field when it parses the configuration, and the deployment stops with \"n.links.forEach is not a function\"", id),
			})
		}
	}
	return issues
}

// checkZRef returns an IssueBadZ if node's z field references neither the
// owning tab nor any existing node in this document. A node with no z (an
// empty string) is treated as valid — flows that explicitly clear z are
// served by the rest of the rules. Mirrors the check the add / update
// write paths run on edits so the validator and the write path agree
// (issue #99).
//
// A document that declares no tab id of its own is the shape create_flow
// takes: Node-RED assigns the new tab id on POST and rewrites every z to
// match, so a z there is provisional rather than a bad reference and is
// not reported (issue #452).
func checkZRef(node map[string]json.RawMessage, doc *flowDoc, mode, tabID string) *FlowIssue {
	z := stringField(node, "z")
	if z == "" {
		return nil
	}
	documentID := stringField(doc.Extra, "id")
	if mode == "create" {
		return nil
	}
	if mode == "update" {
		if tabID == "" {
			tabID = documentID
		}
		if tabID == "" {
			return nil
		}
	} else {
		tabID = documentID
	}
	if tabID == "" || z == tabID {
		return nil
	}
	if doc.exists(z) {
		return nil
	}
	return &FlowIssue{
		Kind:    IssueBadZ,
		NodeID:  nodeID(node),
		Message: badZMessage(nodeID(node), z),
	}
}

func badZMessage(id, z string) string {
	if id == "" {
		return fmt.Sprintf("a node references z=%q which is neither the owning tab nor an existing node in this flow: Node-RED's runtime will crash on deploy with 'Cannot read properties of undefined (reading wires)' if this is written", z)
	}
	return fmt.Sprintf("node %q references z=%q which is neither the owning tab nor an existing node in this flow: Node-RED's runtime will crash on deploy with 'Cannot read properties of undefined (reading wires)' if this is written", id, z)
}

// ValidateFlows validates a flow document and returns every issue.
//
// raw is one of:
//
//   - a single nested tab doc (the shape ValidateFlow already accepts);
//   - a flat array of tabs and nodes (the shape GET /flows returns).
//
// A flat array is judged as a whole first (issue #336): ids must be
// unique across every tab, subflow and configuration node, every entry
// needs a type, and every node must belong to a tab or a subflow
// definition. Then the rules of each tab and each subflow definition run
// over its members. Validating one rebuilt tab at a time used to drop
// every entry outside the tabs, and to miss an id shared by two tabs.
//
// These are the rules the full deployment path applies
// (ValidateEffectiveConfig), with one exception: an instance of a subflow
// whose definition is not in the payload is not reported. validate_flow
// never contacts the runtime, and the definition may already be deployed.
//
// An empty array, or a flat array with no "type":"tab" element, falls
// through to ValidateFlow, which reports a single invalid_document issue.
// That keeps the "this is not a flow document" answer for genuinely
// broken input (issue #413 made the flat shape acceptable at all).
func ValidateFlows(raw RawFlow) []FlowIssue { return validateFlowsMode(raw, "", "") }

// ValidateFlowsMode adds create/update context for a nested tab document. Flat configurations keep their existing verdict.
func ValidateFlowsMode(raw RawFlow, mode, tabID string) []FlowIssue {
	return validateFlowsMode(raw, mode, tabID)
}

func validateFlowsMode(raw RawFlow, mode, tabID string) []FlowIssue {
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err != nil {
		// Not a JSON array; treat as a single tab doc.
		return validateFlowMode(raw, true, mode, tabID)
	}
	if !hasIdentifiedTab(arr) {
		// A flat array with no tabs is not a valid flow document; let
		// ValidateFlow surface that as a single invalid_document issue.
		return ValidateFlow(raw)
	}
	all := []FlowIssue{}
	for _, issue := range effectiveConfigIssues(arr) {
		if issue.Kind == IssueMissingSubflow {
			continue
		}
		all = append(all, issue)
	}
	return all
}

// hasIdentifiedTab reports whether a flat array holds at least one tab with an id.
func hasIdentifiedTab(arr []json.RawMessage) bool {
	for _, item := range arr {
		var meta struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal(item, &meta); err == nil && meta.Type == "tab" && meta.ID != "" {
			return true
		}
	}
	return false
}

// jsonTypeOf reports the JSON shape a raw value carries — "object", "array",
// "string", "number", "boolean", "null", or "empty". Used to surface a useful
// message when a node's wires field is the wrong shape (the most common case
// is a single string like "not-an-array" produced by an LLM). It only inspects
// the first non-whitespace byte, which is enough to disambiguate the JSON
// grammar without paying for a full decode.
func jsonTypeOf(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) == 0 {
		return "empty"
	}
	switch s[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

// invalidWiresMessage formats a FlowIssue message for a node whose wires
// field is the wrong shape. Names the node id when one is present, and
// always reports the actual JSON type encountered so the operator can fix
// it without re-parsing the document.
func invalidWiresMessage(id string, raw json.RawMessage) string {
	got := jsonTypeOf(raw)
	if id == "" {
		return fmt.Sprintf("a node has invalid wires (expected array of arrays, got %s); Node-RED will reject the whole flow at deploy time", got)
	}
	return fmt.Sprintf("node %q has invalid wires (expected array of arrays, got %s); Node-RED will reject the whole flow at deploy time", id, got)
}
