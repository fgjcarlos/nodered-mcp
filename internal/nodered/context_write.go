package nodered

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"time"
)

// The inject request only acknowledges delivery. Publish the store callback's
// result in the temporary function's private context before tearing it down.
const contextAckKey = "mcpContextAck"
const contextWriterCode = `const target = msg.scope === "global" ? global : flow;
try {
    target.set(msg.key, msg.value, err => context.set("mcpContextAck", !err, () => {}));
} catch (err) {
    context.set("mcpContextAck", false, () => {});
}
return null;`

// CheckContextHelperTypes refuses a helper forbidden by the node type policy.
func (c *Client) CheckContextHelperTypes() error {
	for _, typ := range []string{"function", "inject"} {
		if !c.NodeTypeAllowed(typ) {
			return &DeniedNodeError{NodeType: typ}
		}
	}
	return nil
}

// SetContext writes via a pair of disconnected temporary nodes. Existing
// entries are never changed, and every deployment is revisioned and nodes-only.
func (c *Client) SetContext(ctx context.Context, scope, tabID, key string, value json.RawMessage) error {
	if err := c.CheckContextHelperTypes(); err != nil {
		return err
	}
	version := c.CachedNodeRedVersion()
	if !version.Known && !c.skipVersionProbe {
		// The cache remembers a failed probe for a while. This write is
		// refused on an unknown version, so ask a runtime that may have
		// come up since instead of refusing on old news.
		version = detectNodeRedVersion(ctx, c)
	}
	// 2.0.0 is the first release whose inject node accepts a message.
	if !version.AtLeast(2, 0, 0) {
		return errors.New("set_context requires a detected Node-RED version of 2.0.0 or later; no context write was started")
	}
	release, err := c.writeGuard(ctx)
	if err != nil {
		return err
	}
	defer release()

	snap, err := c.readFlowSnapshot(ctx)
	if err != nil {
		return err
	}
	index, err := indexFlowEntries(snap.flows)
	if err != nil {
		return err
	}
	if scope == "flow" {
		if nodeType(index[tabID]) != "tab" {
			return flowTabNotFound(tabID)
		}
		if string(index[tabID]["disabled"]) == "true" {
			return fmt.Errorf("flow tab %q is disabled; no context write was started", tabID)
		}
	} else if scope != "global" {
		return fmt.Errorf("unsupported write context scope %q", scope)
	}
	var injectID, functionID string
	for {
		var token [8]byte
		if _, err := cryptorand.Read(token[:]); err != nil {
			return fmt.Errorf("generating temporary helper IDs: %w", err)
		}
		if scope == "global" {
			tabID = fmt.Sprintf("mcp_ctx_tab_%x", token)
			if index[tabID] != nil {
				continue
			}
		}
		injectID, functionID = fmt.Sprintf("mcp_ctx_inj_%x", token), fmt.Sprintf("mcp_ctx_fn_%x", token)
		if index[injectID] == nil && index[functionID] == nil {
			break
		}
	}
	inject := json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"inject","z":%q,"name":"MCP temporary context inject","props":[],"x":140,"y":140,"wires":[[%q]]}`, injectID, tabID, functionID))
	function := json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"function","z":%q,"name":"MCP temporary context writer","func":%q,"outputs":0,"x":320,"y":140,"wires":[]}`, functionID, tabID, contextWriterCode))
	candidate := append([]json.RawMessage{}, snap.flows...)
	if scope == "global" {
		candidate = append(candidate, json.RawMessage(fmt.Sprintf(`{"id":%q,"type":"tab","label":"__mcp_context_helper__"}`, tabID)))
	}
	candidate = append(candidate, inject, function)
	document := json.RawMessage(fmt.Sprintf(`{"nodes":[%s,%s]}`, inject, function))
	if err := c.validateRegisteredNodeTypes(ctx, document, snap.flows); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"scope": scope, "key": key, "value": value, "__user_inject_props__": []any{}})
	if err != nil {
		return fmt.Errorf("encoding context write: %w", err)
	}

	if _, err := c.saveContextSnapshot(snap.raw); err != nil {
		return err
	}
	installErr := c.deployContextNodes(ctx, snap.rev, candidate)
	if installErr != nil && isVersionMismatch(installErr) {
		return fmt.Errorf("installing temporary context helper: %w", installErr)
	}
	if installErr != nil {
		installErr = fmt.Errorf("installing temporary context helper (context write not dispatched): %w", installErr)
	} else {
		installErr = c.runContextHelper(ctx, candidate, injectID, functionID, body)
	}
	// Cleanup remains bounded even when the caller cancels after the deploy.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.removeContextNodes(cleanupCtx, snap.flows, candidate); err != nil {
		return errors.Join(installErr, fmt.Errorf("temporary context helper cleanup failed (tab %q, nodes %q and %q): %w", tabID, injectID, functionID, err))
	}
	return installErr
}

func (c *Client) deployContextNodes(ctx context.Context, rev string, flows []json.RawMessage) error {
	return c.do(ctx, "POST", "/flows", revisionedFlows{Rev: rev, Flows: flows}, nil, apiV2, func(r *http.Request) {
		r.Header.Set("Node-RED-Deployment-Type", "nodes")
	})
}

func (c *Client) removeContextNodes(ctx context.Context, original, installed []json.RawMessage) error {
	snap, err := c.readFlowSnapshot(ctx)
	if err != nil {
		return err
	}
	if equalContextFlows(snap.flows, original) {
		return nil
	}
	if !equalContextFlows(snap.flows, installed) {
		return errors.New("configuration changed after installation; refusing to remove nodes from a different revision")
	}
	// No snapshot here: this is exactly the configuration saved before the
	// install plus the helper, as just checked.
	return c.deployContextNodes(ctx, snap.rev, original)
}

// Compare the full document without relying on transport JSON formatting. This
// also refuses cleanup if a concurrent editor has wired into the helper.
func equalContextFlows(a, b []json.RawMessage) bool {
	if len(a) != len(b) {
		return false
	}
	decode := func(raw json.RawMessage) any {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		_ = d.Decode(&v)
		return v
	}
	for i := range a {
		if !reflect.DeepEqual(decode(a[i]), decode(b[i])) {
			return false
		}
	}
	return true
}

func (c *Client) runContextHelper(ctx context.Context, installed []json.RawMessage, injectID, functionID string, body json.RawMessage) error {
	snap, err := c.readFlowSnapshot(ctx)
	if err != nil || !equalContextFlows(snap.flows, installed) {
		return errors.New("installed context helper could not be verified; context write not dispatched")
	}
	err = c.InjectNodeWithBody(ctx, injectID, body)
	var notFound *APIError
	if errors.As(err, &notFound) && notFound.StatusCode == http.StatusNotFound {
		// Retry only an explicit missing route, which cannot have dispatched.
		timer := time.NewTimer(200 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		snap, err = c.readFlowSnapshot(ctx)
		if err != nil || !equalContextFlows(snap.flows, installed) {
			return errors.New("installed context helper could not be verified before retry; context write not dispatched")
		}
		err = c.InjectNodeWithBody(ctx, injectID, body)
	}
	if err != nil {
		return fmt.Errorf("dispatching context write (outcome not confirmed): %w", err)
	}
	return c.waitContextAck(ctx, functionID)
}

func (c *Client) waitContextAck(ctx context.Context, functionID string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		raw, err := c.GetContext(ctx, "node", functionID, contextAckKey)
		if err != nil {
			return fmt.Errorf("reading context write acknowledgement (outcome not confirmed): %w", err)
		}
		var ack struct{ Format, Msg string }
		if json.Unmarshal(raw, &ack) == nil && ack.Format == "boolean" {
			if ack.Msg == "true" {
				return nil
			}
			return errors.New("Node-RED rejected the context write")
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for context write acknowledgement (outcome not confirmed): %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
