package nodered

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"time"
)

// Granular edits on a single flow tab.
//
// Without these, changing one property means round-tripping an entire tab
// through a model: read it, reproduce every node verbatim, send it back. Each
// pass is a chance to drop a field it did not recognise or to rewrite a wires
// array by hand. These functions touch only what was asked for and leave every
// other byte of every other node exactly as it was.
//
// They all work on the document GET /flow/:id returns — {"id","label","nodes"}
// — and they all return a new document rather than mutating in place.

// editFlow reads a tab, applies one granular edit, and writes it back.
//
// The write goes through the same path as a hand-written one, so every edit
// inherits the same guardrails: the wires are validated and a backup is taken
// before anything reaches the runtime.
//
// Issue #345: the configuration, its revision and the base of the edit come
// from ONE read. The edit used to be built on the nested GET /flow/:id and
// deployed with the revision of a later GET /flows — two snapshots of the
// runtime, and a change that landed in between was overwritten without a
// conflict. The base of the edit is now the tab as the deployment's own
// snapshot holds it, so a change another editor made to a property this edit
// does not touch survives it.
//
// Issue #453: a deployment the runtime refuses with 409 version_mismatch is
// retried. That refusal is deterministic — the runtime applied nothing — so
// the flow is read again and the edit is reapplied to the fresh state, a
// bounded number of times. An ambiguous transport failure is not retried: the
// write may have been applied, and the caller is told so instead.
//
// This is read-modify-write against a live instance. Two concurrent editors
// still race — the loser's change is reapplied on top of the winner's state,
// or stopped by the target guard when it would overwrite the same node.
//
// edit also receives the configuration the snapshot holds, so a check can
// resolve what a subflow instance in the tab runs.
func (c *Client) editFlow(ctx context.Context, flowID string, target flowEditTarget, edit func(tab RawFlow, flows []json.RawMessage) (RawFlow, error)) error {
	release, err := c.writeGuard(ctx)
	if err != nil {
		return err
	}
	defer release()
	if flowID == "" {
		return errors.New("flow id is required")
	}
	snap, err := c.readFlowSnapshot(ctx)
	if err != nil {
		return err
	}
	base := snap.flows
	var refused error
	for attempts := 0; ; {
		current, ok := synthesizeFlowFromFlat(snap.raw, flowID)
		if !ok {
			if attempts == 0 {
				return flowTabNotFound(flowID)
			}
			return &FlowConflictError{Attempts: attempts, Cause: refused}
		}
		// Redeploying over the state the edit was not built on would overwrite
		// the other client's change (issue #453, third acceptance criterion).
		if attempts > 0 && target.changedUnder(base, snap.flows) {
			return &FlowConflictError{Attempts: attempts, Cause: refused}
		}
		next, err := edit(current, snap.flows)
		if err != nil {
			return err
		}
		attempts++
		// deployFlowUpdateOn is the snapshot twin of deployFlowUpdate; the
		// snapshot was already read, and reading it again would be a second
		// snapshot — the very thing this path exists to avoid.
		err = c.deployFlowUpdateOn(ctx, flowID, next, snap, false)
		if err == nil {
			return nil
		}
		if stop := retryAfterRefusal(err, attempts); stop != nil {
			return stop
		}
		refused = err
		if !pauseBeforeRetry(ctx) {
			// The caller gave up waiting, but the last refusal already proved
			// the write was not applied, so this is not an indeterminate outcome.
			return &FlowConflictError{Attempts: attempts, Cause: err}
		}
		if snap, err = c.readFlowSnapshot(ctx); err != nil {
			return err
		}
	}
}

// retryAfterRefusal decides what a refused deployment means (issue #453): nil
// when it is the deterministic 409 version_mismatch and attempts are left, so
// the edit is read again and reapplied; the error to return otherwise.
func retryAfterRefusal(err error, attempts int) error {
	if !isVersionMismatch(err) {
		return err
	}
	if attempts == flowWriteAttempts {
		return &FlowConflictError{Attempts: attempts, Cause: err}
	}
	return nil
}

// flowWriteAttempts bounds a single-flow write: one attempt plus two replays
// of the edit on a freshly read flow (issue #453).
const flowWriteAttempts = 3

// flowWriteBackoff is the ceiling of the randomized wait between attempts. It
// is short: a version conflict is a race between readers, not a slow runtime.
const flowWriteBackoff = 20 * time.Millisecond

// pauseBeforeRetry waits a randomized backoff, so writers that collided do not
// collide again in lockstep. It reports false when the caller's context ends.
func pauseBeforeRetry(ctx context.Context) bool {
	t := time.NewTimer(flowWriteBackoff/2 + mathrand.N(flowWriteBackoff))
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// flowEditTarget is the state a granular edit was computed from: the entries
// whose content the edit depends on, and the entries it requires to be absent.
// A retry after a 409 re-reads the flow and stops when either no longer holds
// (issue #453).
type flowEditTarget struct {
	watch  []string
	absent []string
}

// changedUnder reports whether another client changed the state this edit was
// built on: a watched entry is gone or carries different content, or an entry
// the edit required to be absent now exists.
func (t flowEditTarget) changedUnder(base, fresh []json.RawMessage) bool {
	for _, id := range t.watch {
		before, ok := flowEntryByID(base, id)
		if !ok {
			continue
		}
		after, found := flowEntryByID(fresh, id)
		if !found || !bytes.Equal(canonicalJSON(before), canonicalJSON(after)) {
			return true
		}
	}
	for _, id := range t.absent {
		if _, found := flowEntryByID(fresh, id); found {
			return true
		}
	}
	return false
}

// flowEntryByID finds one entry of a flat configuration array by node id.
func flowEntryByID(items []json.RawMessage, id string) (json.RawMessage, bool) {
	if id == "" {
		return nil, false
	}
	for _, raw := range items {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil && nodeID(m) == id {
			return raw, true
		}
	}
	return nil, false
}

// canonicalJSON re-encodes raw JSON with sorted keys, so two reads of an entry
// the runtime formatted differently still compare equal.
func canonicalJSON(raw json.RawMessage) []byte {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

// AddNode appends a node to a flow tab.
//
// The configured node policy is consulted before the tab is read, so a
// forbidden node type is refused without contacting the runtime.
func (c *Client) AddNode(ctx context.Context, flowID string, node json.RawMessage) error {
	if err := c.deniedNodeType(node); err != nil {
		return err
	}
	var decoded map[string]json.RawMessage
	if json.Unmarshal(node, &decoded) == nil {
		if issues := validateFunctionNode(decoded); len(issues) > 0 {
			return &FlowGuardError{Message: issues[0].Message}
		}
	}
	return c.editFlow(ctx, flowID, flowEditTarget{absent: []string{nodeID(decoded)}}, func(f RawFlow, flows []json.RawMessage) (RawFlow, error) {
		if err := c.deniedSubflowInstance(node, flows); err != nil {
			return nil, err
		}
		// Issue #473: an instance's wires are indexed by its definition's
		// outputs, exactly as instantiate_subflow judges them.
		if err := validateInstancePorts(node, flows); err != nil {
			return nil, err
		}
		next, err := AddNodeToFlow(f, node)
		if err != nil {
			return nil, err
		}
		decoded, err := flowEntry(node)
		if err != nil {
			return nil, err
		}
		id := nodeID(decoded)
		if raw, found := flowEntryByID(flows, id); found {
			existing, err := flowEntry(raw)
			if err != nil {
				return nil, err
			}
			owner := existing
			if nodeType(existing) != "tab" {
				ownerRaw, _ := flowEntryByID(flows, stringField(existing, "z"))
				owner, _ = flowEntry(ownerRaw)
			}
			if nodeType(owner) == "tab" && nodeID(owner) != flowID {
				return nil, fmt.Errorf("Id %q already exists in tab %q (id %q); use a fresh id", id, stringField(owner, "label"), nodeID(owner))
			}
		}
		return next, c.validateRegisteredNodeTypes(ctx, node, flows)
	})
}

// UpdateNode merges properties into one node, leaving the rest of it intact.
//
// A patch may change the node's type, so the policy is judged twice: once
// on the type the patch names, before the tab is read, and once on the
// node as it will be after the merge, which is what the deployment would
// actually carry. Both refusals happen before anything is written.
func (c *Client) UpdateNode(ctx context.Context, flowID, nodeID string, patch map[string]json.RawMessage) error {
	if nodeType := stringField(patch, "type"); nodeType != "" {
		if err := c.deniedNodeTypeForType(nodeType); err != nil {
			return err
		}
	}
	return c.editFlow(ctx, flowID, flowEditTarget{watch: []string{nodeID}}, func(f RawFlow, flows []json.RawMessage) (RawFlow, error) {
		next, err := updateNodeInFlow(f, nodeID, patch, flows)
		if err != nil {
			return nil, err
		}
		if err := c.deniedNodeTypeOfNode(next, nodeID, flows); err != nil {
			return nil, err
		}
		doc, err := decodeFlow(next)
		if err != nil {
			return nil, err
		}
		if collection, index, ok := doc.locate(nodeID); ok {
			node := (*collection)[index]
			if err := validateUpdatedLinks(node, patch, flows); err != nil {
				return nil, err
			}
			if issues := validateFunctionNode(node); len(issues) > 0 {
				return nil, &FlowGuardError{Message: issues[0].Message}
			}
		}
		if raw, found := nodeRawByID(next, nodeID); found {
			// The node as the deployment would carry it: a patch that only
			// touches wires is caught here too (issue #473).
			if err := validateInstancePorts(raw, flows); err != nil {
				return nil, err
			}
			return next, c.validateRegisteredNodeTypes(ctx, raw, flows)
		}
		return next, nil
	})
}

// DeleteNode removes a node and every reference to it.
func (c *Client) DeleteNode(ctx context.Context, flowID, nodeID string) error {
	return c.editFlow(ctx, flowID, flowEditTarget{watch: []string{nodeID}}, func(f RawFlow, _ []json.RawMessage) (RawFlow, error) {
		return DeleteNodeFromFlow(f, nodeID)
	})
}

// ConnectNodes wires one node's output port to another node.
//
// A wire into or out of a forbidden node is what puts it in a position to
// run, so the nodes this call touches are judged like a patched node is.
// The judgement happens after the tab is read (the effective wiring is not
// known before that) but before anything is deployed.
func (c *Client) ConnectNodes(ctx context.Context, flowID, fromID string, port int, toID string) error {
	return c.editFlow(ctx, flowID, flowEditTarget{watch: []string{fromID, toID}}, func(f RawFlow, flows []json.RawMessage) (RawFlow, error) {
		next, err := ConnectNodesInFlow(f, fromID, port, toID)
		if err != nil {
			return nil, err
		}
		if err := c.deniedNodeTypeOfNode(next, fromID, flows); err != nil {
			return nil, err
		}
		// A wire grown past the outputs of the source's subflow definition
		// never fires (issue #473).
		if raw, found := nodeRawByID(next, fromID); found {
			if err := validateInstancePorts(raw, flows); err != nil {
				return nil, err
			}
		}
		return next, c.deniedNodeTypeOfNode(next, toID, flows)
	})
}

// flowDoc is a tab decoded just far enough to reach the objects it holds.
//
// Node-RED keeps a tab's contents in two arrays and decides between them by one
// rule, in runtime/lib/flows/util.js: an object carrying both x and y canvas
// coordinates goes into "nodes", anything else into "configs". Shared brokers,
// server definitions and credential holders therefore live in "configs" even
// though they belong to the tab. Editing has to honour that split, or a node
// filed into the wrong array vanishes from the canvas.
//
// Every other tab property stays in Extra as raw bytes and is written back
// untouched.
type flowDoc struct {
	Extra   map[string]json.RawMessage
	Nodes   []map[string]json.RawMessage
	Configs []map[string]json.RawMessage
}

// decodeFlow splits a tab document into its two object collections and
// everything else.
func decodeFlow(raw RawFlow) (*flowDoc, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("not a valid flow document: %w", err)
	}
	doc := &flowDoc{Extra: top}

	for key, into := range map[string]*[]map[string]json.RawMessage{
		"nodes":   &doc.Nodes,
		"configs": &doc.Configs,
	} {
		raw, ok := top[key]
		if !ok {
			// Both keys are optional: Node-RED omits configs entirely when a
			// flow has none, and an empty tab has no nodes.
			continue
		}
		if err := json.Unmarshal(raw, into); err != nil {
			return nil, fmt.Errorf("flow document has an unreadable %s array: %w", key, err)
		}
		delete(doc.Extra, key)
	}
	return doc, nil
}

// encode rebuilds the tab document from its parts.
func (d *flowDoc) encode() (RawFlow, error) {
	out := make(map[string]json.RawMessage, len(d.Extra)+2)
	for k, v := range d.Extra {
		out[k] = v
	}

	nodes, err := json.Marshal(d.Nodes)
	if err != nil {
		return nil, fmt.Errorf("re-encoding nodes: %w", err)
	}
	out["nodes"] = nodes

	// Node-RED drops the key when there are no config nodes; emitting an empty
	// array would show up as a difference on every write.
	if len(d.Configs) > 0 {
		configs, err := json.Marshal(d.Configs)
		if err != nil {
			return nil, fmt.Errorf("re-encoding configs: %w", err)
		}
		out["configs"] = configs
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("re-encoding flow: %w", err)
	}
	return encoded, nil
}

// hasCanvasPosition reports whether a node carries the x/y coordinates that
// decide which collection Node-RED files it under.
func hasCanvasPosition(node map[string]json.RawMessage) bool {
	_, hasX := node["x"]
	_, hasY := node["y"]
	return hasX && hasY
}

// nodeID reads a node's id, or "" when it has none.
func nodeID(node map[string]json.RawMessage) string {
	raw, ok := node["id"]
	if !ok {
		return ""
	}
	var id string
	if json.Unmarshal(raw, &id) != nil {
		return ""
	}
	return id
}

// locate finds a node by id in either collection, returning the collection it
// lives in and its position. The collection is returned as a pointer so callers
// can remove from it. found is false when no such id exists.
func (d *flowDoc) locate(id string) (collection *[]map[string]json.RawMessage, index int, found bool) {
	for _, c := range []*[]map[string]json.RawMessage{&d.Nodes, &d.Configs} {
		for i, n := range *c {
			if nodeID(n) == id {
				return c, i, true
			}
		}
	}
	return nil, 0, false
}

// exists reports whether any object in the tab already uses this id.
func (d *flowDoc) exists(id string) bool {
	_, _, found := d.locate(id)
	return found
}

// AddNodeToFlow appends a node to a tab. The node is stored as supplied; only
// its id and references are inspected, to reject a collision or a write that
// would leave the runtime with dangling config-node references.
func AddNodeToFlow(flow RawFlow, node json.RawMessage) (RawFlow, error) {
	doc, err := decodeFlow(flow)
	if err != nil {
		return nil, err
	}

	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(node, &decoded); err != nil {
		return nil, fmt.Errorf("node is not a valid JSON object: %w", err)
	}
	id := nodeID(decoded)
	if id == "" {
		return nil, fmt.Errorf("node needs a non-empty id: wires reference nodes by id")
	}
	if t := nodeType(decoded); t == "" {
		return nil, fmt.Errorf("node %q: type is required and must not be empty or null", id)
	}
	// Node-RED accepts duplicate ids and then behaves according to ordering,
	// which is a bug that surfaces far from its cause. Check both collections:
	// an id shared with a config node collides just as badly.
	if doc.exists(id) {
		return nil, fmt.Errorf("a node with id %q already exists in this flow", id)
	}
	// A node without x/y lands in the "configs" collection, where Node-RED
	// never indexes it as a deployable canvas node — inject nodes placed
	// there never fire, and wires pointing at them look correct yet route
	// nowhere. Reject explicitly so the caller fixes the payload rather
	// than chasing a flow that "looks fine but does nothing".
	if !hasCanvasPosition(decoded) {
		return nil, fmt.Errorf(
			"node %q (%s) is missing x/y canvas coordinates; add them before calling add_node "+
				"(a typical inject node carries x:140,y:140 — Node-RED files anything without "+
				"coords into the configs collection and the runtime will not deploy it)",
			id, nodeType(decoded),
		)
	}
	// The runtime crashes with `Cannot read properties of undefined (reading
	// 'wires')` if a node references a z that does not resolve — a config
	// node referenced from a canvas node, or a canvas node pointing at an
	// unknown tab. Verify the z either is the owning tab or names an existing
	// node in this doc.
	if err := validateZRef(doc, stringField(decoded, "z")); err != nil {
		return nil, fmt.Errorf("node %q (%s): %w", id, nodeType(decoded), err)
	}

	doc.Nodes = append(doc.Nodes, decoded)
	return doc.encode()
}

// validateZRef returns nil if z resolves to the owning tab or to an existing
// node in this document. Returning a non-nil error fails the write loud
// rather than letting Node-RED silently rewrite a bad z to the owning tab id
// (which loses the wire the model intended — issue #99).
//
// Used by the add / update write paths to surface the bad z before the
// runtime accepts it. The read-only validate_flow tool reuses the same rule
// via checkZRef so the validator and the write path agree.
func validateZRef(doc *flowDoc, z string) error {
	if z == "" {
		return nil
	}
	if tabID := stringField(doc.Extra, "id"); z == tabID {
		return nil
	}
	if doc.exists(z) {
		return nil
	}
	return fmt.Errorf(
		"references z=%q which is neither the owning tab nor an existing "+
			"node in this flow: Node-RED's runtime will crash on deploy with "+
			"'Cannot read properties of undefined (reading wires)' if this is written",
		z,
	)
}

// nodeType reads a node's type field, returning "" when absent or unreadable.
func nodeType(node map[string]json.RawMessage) string {
	var t string
	if err := json.Unmarshal(node["type"], &t); err != nil {
		return ""
	}
	return t
}

// stringField reads a top-level string field, returning "" when absent.
func stringField(m map[string]json.RawMessage, key string) string {
	var s string
	if err := json.Unmarshal(m[key], &s); err != nil {
		return ""
	}
	return s
}

// UpdateNodeInFlow merges patch into one node's properties. Keys present in
// patch are replaced; every other property — including ones this package knows
// nothing about — is left byte-for-byte intact.
func UpdateNodeInFlow(flow RawFlow, id string, patch map[string]json.RawMessage) (RawFlow, error) {
	return updateNodeInFlow(flow, id, patch, nil)
}

func updateNodeInFlow(flow RawFlow, id string, patch map[string]json.RawMessage, flows []json.RawMessage) (RawFlow, error) {
	if id == "" {
		return nil, fmt.Errorf("node id is required")
	}
	if len(patch) == 0 {
		return nil, fmt.Errorf("nothing to update: the patch is empty")
	}
	// Renaming a node orphans every wire that points at it, and the damage
	// shows up as a flow that silently stops running.
	if _, ok := patch["id"]; ok {
		return nil, fmt.Errorf("a node's id cannot be changed: wires reference it")
	}
	// A patch that sets type to "" or null would produce a broken runtime entry.
	if rawType, ok := patch["type"]; ok {
		var t string
		if json.Unmarshal(rawType, &t) != nil || t == "" {
			return nil, fmt.Errorf("node %q: type must not be set to empty or null", id)
		}
	}

	doc, err := decodeFlow(flow)
	if err != nil {
		return nil, err
	}
	collection, i, found := doc.locate(id)
	if !found {
		return nil, fmt.Errorf("no node with id %q in this flow", id)
	}

	node := (*collection)[i]
	for k, v := range patch {
		node[k] = v
	}
	// A patch may rewrite z to a value that does not name the owning tab
	// or any existing node in this flow. Node-RED silently rewrites such
	// z to the owning tab id, which loses the wire the model intended —
	// issue #99. Same check AddNodeToFlow runs on the new-node path.
	z := stringField(node, "z")
	if err := validateZRef(doc, z); err != nil {
		if tabRaw, found := flowEntryByID(flows, z); found {
			tab, _ := flowEntry(tabRaw)
			if nodeType(tab) == "tab" {
				return nil, fmt.Errorf("update_node cannot move node %q to tab %q (id %q); use delete_node + add_node", id, stringField(tab, "label"), z)
			}
		}
		return nil, fmt.Errorf("node %q (%s): %w", id, nodeType(node), err)
	}
	if err := validateUpdatedGroup(doc, node, patch); err != nil {
		return nil, err
	}
	if err := validateUpdatedOutputWires(node, patch); err != nil {
		return nil, err
	}
	return doc.encode()
}

// DeleteNodeFromFlow removes a node and every reference to it: the wires
// aimed at it, the `links` of link out nodes, the `nodes` of groups and the
// `scope` of catch, status and complete nodes. When the node is a group its
// members move up to that group's parent, or lose their group when it was
// top-level. Leaving any of these behind would produce exactly the dangling
// references Node-RED itself accepts in silence (issue #450).
func DeleteNodeFromFlow(flow RawFlow, id string) (RawFlow, error) {
	if id == "" {
		return nil, fmt.Errorf("node id is required")
	}
	doc, err := decodeFlow(flow)
	if err != nil {
		return nil, err
	}
	collection, i, found := doc.locate(id)
	if !found {
		return nil, fmt.Errorf("no node with id %q in this flow", id)
	}
	parentG := stringField((*collection)[i], "g")

	*collection = append((*collection)[:i], (*collection)[i+1:]...)

	// Only canvas nodes carry wires, links, groups or scope, but sweeping both
	// collections costs nothing and cannot miss a reference.
	for _, node := range append(append([]map[string]json.RawMessage{}, doc.Nodes...), doc.Configs...) {
		if err := forgetNode(node, id, parentG); err != nil {
			return nil, err
		}
	}
	return doc.encode()
}

// forgetNode strips id from one remaining node: from every port of its
// wires, from the `links` of a link out, from the `nodes` of a group and from
// the `scope` of catch, status and complete nodes. A member of the deleted
// group moves up to that group's parent (parentG), or loses its group when
// the deleted one was top-level.
func forgetNode(node map[string]json.RawMessage, id, parentG string) error {
	if err := stripWires(node, id); err != nil {
		return err
	}
	for _, key := range []string{"links", "scope", "nodes"} {
		stripRef(node, key, id)
	}
	if stringField(node, "g") == id {
		if parentG == "" {
			delete(node, "g")
		} else {
			node["g"], _ = json.Marshal(parentG)
		}
	}
	return nil
}

// stripWires removes id from every port of a node's wires. A node without
// wires (a config node, for instance) is left alone.
func stripWires(node map[string]json.RawMessage, id string) error {
	wires, err := decodeWires(node)
	if err != nil || wires == nil {
		return nil
	}
	changed := false
	for p, port := range wires {
		kept := port[:0:0]
		for _, target := range port {
			if target == id {
				changed = true
				continue
			}
			kept = append(kept, target)
		}
		wires[p] = kept
	}
	if changed {
		return setWires(node, wires)
	}
	return nil
}

// stripRef removes id from a string-array field such as the `links` of a
// link out, the `nodes` of a group or the `scope` of catch, status and
// complete nodes. A field that is absent, null, unreadable or does not hold
// id is left untouched.
func stripRef(node map[string]json.RawMessage, key, id string) {
	var refs []string
	if json.Unmarshal(node[key], &refs) != nil {
		return
	}
	kept := make([]string, 0, len(refs))
	found := false
	for _, ref := range refs {
		if ref == id {
			found = true
			continue
		}
		kept = append(kept, ref)
	}
	if found {
		node[key], _ = json.Marshal(kept)
	}
}

// ConnectNodesInFlow wires an output port of one node to another. The port is
// appended to, not replaced, and the wires array grows if the port index is
// beyond its current length — a switch node's later outputs do not exist in
// the array until something uses them. A wire the runtime would never carry is
// refused, and a wire that already exists is reported as ErrWireExists so the
// caller does not deploy an unchanged tab.
func ConnectNodesInFlow(flow RawFlow, fromID string, port int, toID string) (RawFlow, error) {
	if fromID == "" || toID == "" {
		return nil, fmt.Errorf("both a source and a target node id are required")
	}
	// Wiring a node to itself is an instant infinite loop at runtime: the
	// source fires, the wire routes the message back to the same source,
	// which fires again, and Node-RED's event loop saturates on the first
	// inject. Refuse it explicitly so the caller fixes the topology rather
	// than discovering it as a runtime that hangs on deploy.
	if fromID == toID {
		return nil, fmt.Errorf("cannot wire node %q to itself: creates an infinite message loop", fromID)
	}
	if port < 0 || port > 999 {
		return nil, fmt.Errorf("port %d is out of range (0-999); most nodes have 1 output and switch nodes have at most a few", port)
	}

	doc, err := decodeFlow(flow)
	if err != nil {
		return nil, err
	}
	src, err := wireEndpoints(doc, fromID, toID)
	if err != nil {
		return nil, err
	}

	srcType, _ := jsTypeString(src["type"])
	if n, ok := declaredOutputs(semanticNode{fromID, srcType, src}); ok && port >= n {
		return nil, fmt.Errorf("node %q has %d output(s); port %d does not exist and a wire there would never fire", fromID, n, port)
	}

	wires, err := decodeWires(src)
	if err != nil {
		return nil, err
	}
	for len(wires) <= port {
		wires = append(wires, []string{})
	}
	// Node-RED tolerates a duplicated target but then delivers the message
	// twice, which reads as a flow that fires everything twice. The caller
	// is told instead of the tab being written back unchanged: that no-op
	// used to be reported as "Wired" after a deployment and a backup
	// (issue #448).
	for _, existing := range wires[port] {
		if existing == toID {
			return nil, fmt.Errorf("%w: node %q output %d already wires to %q", ErrWireExists, fromID, port, toID)
		}
	}
	wires[port] = append(wires[port], toID)

	if err := setWires(src, wires); err != nil {
		return nil, err
	}
	return doc.encode()
}

// decodeWires reads a node's wires array. A node without wires (a config node,
// for instance) yields nil, which callers treat as "nothing to do".
func decodeWires(node map[string]json.RawMessage) ([][]string, error) {
	raw, ok := node["wires"]
	if !ok {
		return nil, nil
	}
	var wires [][]string
	if err := json.Unmarshal(raw, &wires); err != nil {
		return nil, fmt.Errorf("node %q has an unreadable wires array: %w", nodeID(node), err)
	}
	return wires, nil
}

func setWires(node map[string]json.RawMessage, wires [][]string) error {
	encoded, err := json.Marshal(wires)
	if err != nil {
		return fmt.Errorf("re-encoding wires: %w", err)
	}
	node["wires"] = encoded
	return nil
}
