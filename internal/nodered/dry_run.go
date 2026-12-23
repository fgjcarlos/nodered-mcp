package nodered

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Dry runs of the writes that change the flow configuration (issues #524 and
// #532).
//
// A dry run calls the same method as the write, with a context from
// WithDryRun. The method reads, builds and checks exactly as it would, and the
// last step, which would save a backup and deploy, records the resulting
// configuration instead. The two therefore cannot drift apart. As a second
// guard, doURL refuses every request that is not a read under such a context.

type dryRunKey struct{}

type dryRun struct {
	recorded      bool
	before, after []json.RawMessage
}

// WithDryRun returns a context under which a write is recorded, not made.
func WithDryRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunKey{}, &dryRun{})
}

func dryRunFrom(ctx context.Context) *dryRun {
	d, _ := ctx.Value(dryRunKey{}).(*dryRun)
	return d
}

// DryRunDiff returns what the writes made under ctx would change. dry is false
// when ctx does not come from WithDryRun, so the writes were real.
func DryRunDiff(ctx context.Context) (diff FlowsDiff, dry bool) {
	d := dryRunFrom(ctx)
	if d == nil {
		return FlowsDiff{}, false
	}
	return DiffFlows(RawFlow(rawSlice(d.before)), RawFlow(rawSlice(d.after))), true
}

// record keeps the configuration a write would leave. One operation can make
// several writes: the difference goes from the first base to the last result.
func (d *dryRun) record(before, after []json.RawMessage) {
	if !d.recorded {
		d.before, d.recorded = before, true
	}
	d.after = after
}

// recordWrite stands in for a write whose result apply computes from the
// current configuration. It reports false, and does nothing, when ctx is not a
// dry run. The configuration is read once: a later write of the same operation
// builds on what the previous one would have left.
func (c *Client) recordWrite(ctx context.Context, apply func(current []json.RawMessage) ([]json.RawMessage, error)) (dry bool, err error) {
	d := dryRunFrom(ctx)
	if d == nil {
		return false, nil
	}
	current := d.after
	if !d.recorded {
		raw, err := c.ListFlows(ctx)
		if err != nil {
			return true, err
		}
		current = FlowArray(raw)
	}
	next, err := apply(current)
	if err != nil {
		return true, err
	}
	d.record(current, next)
	return true, nil
}

// replaceAll is the result of a full deployment.
func replaceAll(next []json.RawMessage) func([]json.RawMessage) ([]json.RawMessage, error) {
	return func([]json.RawMessage) ([]json.RawMessage, error) { return next, nil }
}

// withoutTab is the result of DELETE /flow/:id, which the runtime computes
// itself: the tab goes, and so does everything whose z is the tab. A tab that
// does not exist is the 404 the runtime answers.
func withoutTab(id string) func([]json.RawMessage) ([]json.RawMessage, error) {
	return func(current []json.RawMessage) ([]json.RawMessage, error) {
		found := false
		next := make([]json.RawMessage, 0, len(current))
		for _, raw := range current {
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
			return nil, &APIError{StatusCode: http.StatusNotFound, Method: "DELETE", Path: "/flow/" + id, Body: "flow tab not found in current configuration"}
		}
		return next, nil
	}
}

// withGlobal is the result of PUT /flow/global, which the runtime computes
// itself: it keeps the tabs and what belongs to a tab, and replaces everything
// else with the config nodes and the definitions of the request.
func withGlobal(subflows, configs []json.RawMessage) func([]json.RawMessage) ([]json.RawMessage, error) {
	return func(current []json.RawMessage) ([]json.RawMessage, error) {
		tabs := make(map[string]bool)
		for _, raw := range current {
			if item := decodeFlowItem(raw); item.Type == "tab" {
				tabs[item.ID] = true
			}
		}
		next := make([]json.RawMessage, 0, len(current))
		for _, raw := range current {
			if item := decodeFlowItem(raw); item.Type == "tab" || tabs[item.Z] {
				next = append(next, raw)
			}
		}
		next = append(next, configs...)
		for _, raw := range subflows {
			var def map[string]json.RawMessage
			if err := json.Unmarshal(raw, &def); err != nil {
				return nil, fmt.Errorf("decoding subflow definition: %w", err)
			}
			for _, key := range []string{"nodes", "configs"} {
				var members []json.RawMessage
				if err := json.Unmarshal(def[key], &members); def[key] != nil && err != nil {
					return nil, fmt.Errorf("decoding the %s of a subflow definition: %w", key, err)
				}
				next = append(next, members...)
				delete(def, key)
			}
			top, err := json.Marshal(def)
			if err != nil {
				return nil, err
			}
			next = append(next, top)
		}
		return next, nil
	}
}
