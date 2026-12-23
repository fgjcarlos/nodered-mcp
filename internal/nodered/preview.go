package nodered

import (
	"context"
	"encoding/json"
	"net/http"
)

// Previews of the writes that replace or delete whole tabs (issue #524).
//
// Each one shares the preparation of its write: the same document is built and
// the same checks refuse it, with the same error. A preview only sends read
// requests, saves no backup and does not take the write lock.

// PreviewSetFlows reports what SetFlows, or SetFlowsUnchecked when validate is
// false, would change.
func (c *Client) PreviewSetFlows(ctx context.Context, flows []json.RawMessage, validate bool) (FlowsDiff, error) {
	body, err := c.prepareSetFlows(ctx, flows, validate)
	if err != nil {
		return FlowsDiff{}, err
	}
	return c.previewFullDeploy(ctx, RawFlow(body))
}

// PreviewRestoreFlows reports what RestoreFlows, or RestoreFlowsUnchecked when
// validate is false, would change.
func (c *Client) PreviewRestoreFlows(ctx context.Context, backup RawFlow, validate bool) (FlowsDiff, error) {
	if _, err := c.prepareRestore(backup, validate); err != nil {
		return FlowsDiff{}, err
	}
	return c.previewFullDeploy(ctx, backup)
}

func (c *Client) previewFullDeploy(ctx context.Context, next RawFlow) (FlowsDiff, error) {
	current, err := c.ListFlows(ctx)
	if err != nil {
		return FlowsDiff{}, err
	}
	return DiffFlows(current, next), nil
}

// PreviewUpdateFlow reports what UpdateFlow would change.
func (c *Client) PreviewUpdateFlow(ctx context.Context, id string, flow RawFlow) (FlowsDiff, error) {
	if err := c.checkFlowUpdate(id, flow); err != nil {
		return FlowsDiff{}, err
	}
	snap, err := c.readFlowUpdateBase(ctx, flow)
	if err != nil {
		return FlowsDiff{}, err
	}
	next, err := c.applyFlowUpdates(ctx, snap, true, []tabUpdate{{id: id, flow: flow}})
	if err != nil {
		return FlowsDiff{}, err
	}
	return diffEntries(snap.flows, next)
}

// PreviewDeleteFlow reports what DeleteFlow would remove. The runtime applies
// the deletion itself, so this repeats its rule: the tab and everything whose
// z is the tab. A tab that does not exist is the 404 the runtime answers.
func (c *Client) PreviewDeleteFlow(ctx context.Context, id string) (FlowsDiff, error) {
	if err := checkFlowDeletion(id); err != nil {
		return FlowsDiff{}, err
	}
	current, err := c.ListFlows(ctx)
	if err != nil {
		return FlowsDiff{}, err
	}
	found := false
	entries := FlowArray(current)
	next := make([]json.RawMessage, 0, len(entries))
	for _, raw := range entries {
		var meta nodeMeta
		_ = json.Unmarshal(raw, &meta)
		if meta.ID == id && meta.Type == "tab" {
			found = true
		}
		if meta.ID != id && meta.Z != id {
			next = append(next, raw)
		}
	}
	if !found {
		return FlowsDiff{}, &APIError{StatusCode: http.StatusNotFound, Method: "DELETE", Path: "/flow/" + id, Body: "flow tab not found in current configuration"}
	}
	return diffEntries(entries, next)
}

func diffEntries(before, after []json.RawMessage) (FlowsDiff, error) {
	b, err := json.Marshal(before)
	if err != nil {
		return FlowsDiff{}, err
	}
	a, err := json.Marshal(after)
	if err != nil {
		return FlowsDiff{}, err
	}
	return DiffFlows(b, a), nil
}
