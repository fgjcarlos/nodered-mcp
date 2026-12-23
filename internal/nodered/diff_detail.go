package nodered

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// What changed inside each node (issue #525). A diff that only names the
// changed nodes sends the caller to compare two configurations by hand.

const (
	// diffValueLimit is the length up to which a value is reported whole.
	// Above it only the part that changed is, with diffContext characters
	// around it: in a long function body, the line that changed is the answer.
	diffValueLimit = 200
	diffContext    = 40
	// diffExcerptLimit caps that part.
	diffExcerptLimit = 400
)

// PropertyChange is one property that differs. Before is absent when the
// property was added and After when it was removed; a property set to null
// carries a null.
type PropertyChange struct {
	Name   string          `json:"name"`
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
	// Excerpt marks Before and After as text around the first difference,
	// not as the whole value.
	Excerpt bool `json:"excerpt,omitempty"`
	// Line is where the excerpt's first difference is, in a multi-line text.
	Line int `json:"line,omitempty"`
	// More says that the difference goes on after the excerpt.
	More bool `json:"more,omitempty"`
	// Hidden marks credentials, whose values are never reported.
	Hidden bool `json:"hidden,omitempty"`
}

// LimitDetail keeps the properties of the first changed objects, up to maxNodes
// objects and maxBytes of values, and drops the rest. It returns how many
// objects lost theirs. The objects themselves are always reported.
func (d *FlowsDiff) LimitDetail(maxNodes, maxBytes int) (omitted int) {
	nodes, size := 0, 0
	for i := range d.Changed {
		c := &d.Changed[i]
		if len(c.Properties) == 0 {
			continue
		}
		nodes++
		for _, p := range c.Properties {
			size += len(p.Name) + len(p.Before) + len(p.After)
		}
		if nodes > maxNodes || size > maxBytes {
			c.Properties = nil
			omitted++
		}
	}
	return omitted
}

// describeChange is describe for an object present on both sides. Moving a
// node on the canvas does not change what it does, so an object that only
// moved is marked as such instead of listing coordinates.
func describeChange(before, after json.RawMessage, names []string) FlowChange {
	// Describe the new version: that is the state to reason about.
	c := describe(after)
	if !slices.ContainsFunc(names, func(name string) bool { return !isCanvasProperty(name) }) {
		c.MovedOnly = true
		return c
	}
	var oldProps, newProps map[string]json.RawMessage
	_ = json.Unmarshal(before, &oldProps)
	_ = json.Unmarshal(after, &newProps)
	for _, name := range names {
		c.Properties = append(c.Properties, describeProperty(name, oldProps[name], newProps[name]))
	}
	return c
}

func isCanvasProperty(name string) bool {
	return name == "x" || name == "y" || name == "w" || name == "h"
}

// changedProperties names, in order, the properties of two flow entries that
// differ by value.
func changedProperties(a, b map[string]any) []string {
	names := make(map[string]bool)
	for name, value := range a {
		if other, found := b[name]; !found || !reflect.DeepEqual(value, other) {
			names[name] = true
		}
	}
	for name := range b {
		if _, found := a[name]; !found {
			names[name] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func describeProperty(name string, before, after json.RawMessage) PropertyChange {
	// Node-RED never returns credentials, but a document about to be
	// deployed can carry them.
	if name == "credentials" {
		return PropertyChange{Name: name, Hidden: true}
	}
	oldText, oldIsText := valueText(before)
	newText, newIsText := valueText(after)
	if len(oldText) <= diffValueLimit && len(newText) <= diffValueLimit {
		return PropertyChange{Name: name, Before: before, After: after}
	}

	p := PropertyChange{Name: name, Excerpt: true}
	start, oldEnd, newEnd := differingRange(oldText, newText)
	if before != nil {
		p.Before, p.More = excerpt(oldText, start, oldEnd)
	}
	if after != nil {
		var more bool
		p.After, more = excerpt(newText, start, newEnd)
		p.More = p.More || more
	}
	if (oldIsText || before == nil) && (newIsText || after == nil) {
		if text := string(oldText) + string(newText); strings.Contains(text, "\n") {
			p.Line = 1 + strings.Count(string(oldText[:start]), "\n")
		}
	}
	return p
}

// valueText is the text of a JSON string, or the JSON itself for any other
// value. It works on characters so that an excerpt never cuts one in two.
func valueText(raw json.RawMessage) (text []rune, isString bool) {
	var s string
	if raw != nil && json.Unmarshal(raw, &s) == nil && raw[0] == '"' {
		return []rune(s), true
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, raw)
	return []rune(compact.String()), false
}

// differingRange finds the part between the common beginning and the common
// end of two texts. It starts at the same place in both.
func differingRange(a, b []rune) (start, aEnd, bEnd int) {
	shortest := min(len(a), len(b))
	for start < shortest && a[start] == b[start] {
		start++
	}
	aEnd, bEnd = len(a), len(b)
	for aEnd > start && bEnd > start && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}
	return start, aEnd, bEnd
}

// excerpt is text[start:end] with some context, as a JSON string. An ellipsis
// marks each side that was cut. more is true when the part itself was too long.
func excerpt(text []rune, start, end int) (raw json.RawMessage, more bool) {
	from := max(0, start-diffContext)
	if more = end-start > diffExcerptLimit; more {
		end = start + diffExcerptLimit
	}
	to := min(len(text), end+diffContext)
	if more {
		to = end
	}
	s := string(text[from:to])
	if from > 0 {
		s = "…" + s
	}
	if to < len(text) {
		s += "…"
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimSpace(buf.Bytes()), more
}
