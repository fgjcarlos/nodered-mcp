package nodered

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// changeOf diffs one node against its new version and returns the change.
func changeOf(t *testing.T, before, after string) FlowChange {
	t.Helper()
	d := DiffFlows(RawFlow("["+before+"]"), RawFlow("["+after+"]"))
	if len(d.Changed) != 1 || len(d.Added)+len(d.Removed) != 0 {
		t.Fatalf("want exactly one changed node, got %+v", d)
	}
	return d.Changed[0]
}

func TestDiffListsTheChangedProperties(t *testing.T) {
	c := changeOf(t,
		`{"id":"n1","type":"function","z":"t","name":"Old","outputs":1,"wires":[["a"]],"gone":true,"same":"s","x":1}`,
		`{"id":"n1","type":"function","z":"t","name":"New","outputs":2,"wires":[["a","b"]],"added":null,"same":"s","x":2}`)
	if c.Name != "New" || c.MovedOnly {
		t.Errorf("want the new name and not only moved, got %+v", c)
	}
	got, err := json.Marshal(c.Properties)
	if err != nil {
		t.Fatal(err)
	}
	// "added" is null, not absent; "gone" has no after.
	want := `[{"name":"added","after":null},` +
		`{"name":"gone","before":true},` +
		`{"name":"name","before":"Old","after":"New"},` +
		`{"name":"outputs","before":1,"after":2},` +
		`{"name":"wires","before":[["a"]],"after":[["a","b"]]},` +
		`{"name":"x","before":1,"after":2}]`
	if string(got) != want {
		t.Errorf("properties =\n%s\nwant\n%s", got, want)
	}
}

func TestDiffTellsAMoveFromAChange(t *testing.T) {
	const node = `{"id":"g","type":"group","z":"t","x":%d,"y":%d,"w":%d,"h":%d,"name":%q}`
	before := fmt.Sprintf(node, 1, 1, 1, 1, "a")
	if c := changeOf(t, before, fmt.Sprintf(node, 2, 3, 4, 5, "a")); !c.MovedOnly || c.Properties != nil {
		t.Errorf("a move should have no properties, got %+v", c)
	}
	if c := changeOf(t, before, fmt.Sprintf(node, 2, 1, 1, 1, "b")); c.MovedOnly || len(c.Properties) != 2 {
		t.Errorf("a move and a rename should list both, got %+v", c)
	}
}

// The changed line is what matters in a long text, wherever it is.
func TestDiffExcerptsALongText(t *testing.T) {
	lines := make([]string, 200)
	for i := range lines {
		lines[i] = fmt.Sprintf("const value%d = msg.payload.ñ => %d;", i+1, i+1)
	}
	function := func(body string) string {
		return fmt.Sprintf(`{"id":"n1","type":"function","func":%s}`, mustJSON(t, body))
	}
	before := strings.Join(lines, "\n")
	lines[149] = "const value150 = 'changed ñ';"
	c := changeOf(t, function(before), function(strings.Join(lines, "\n")))

	p := c.Properties[0]
	if p.Name != "func" || !p.Excerpt || p.More || p.Line != 150 {
		t.Errorf("want a complete excerpt at line 150, got %+v", p)
	}
	for side, want := range map[string]string{string(p.Before): "msg.payload.ñ => 150;", string(p.After): "'changed ñ';"} {
		if !strings.Contains(side, want) || !strings.HasPrefix(side, `"…`) || !strings.HasSuffix(side, `…"`) {
			t.Errorf("excerpt = %s, want it to be cut on both sides and to contain %s", side, want)
		}
		if len(side) > 300 || !json.Valid([]byte(side)) {
			t.Errorf("excerpt is too long or not valid JSON: %s", side)
		}
	}
}

func TestDiffExcerptEdges(t *testing.T) {
	long := strings.Repeat("a", 1000)
	node := func(value string) string { return `{"id":"n1","type":"template"` + value + `}` }
	tests := []struct {
		name, before, after string
		wantMore            bool
		wantBefore          bool
		wantAfter           bool
	}{
		{"the whole text changed", `,"v":"` + long + `"`, `,"v":"` + strings.Repeat("b", 1000) + `"`, true, true, true},
		{"added", ``, `,"v":"` + long + `"`, true, false, true},
		{"removed", `,"v":"` + long + `"`, ``, true, true, false},
		{"appended", `,"v":"` + long + `"`, `,"v":"` + long + `b"`, false, true, true},
		{"emptied", `,"v":"` + long + `"`, `,"v":""`, true, true, true},
		{"not a text", `,"v":[1,"` + long + `"]`, `,"v":[2,"` + long + `"]`, false, true, true},
		{"text to another type", `,"v":"` + long + `"`, `,"v":{"k":1}`, true, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := changeOf(t, node(tt.before), node(tt.after)).Properties[0]
			if !p.Excerpt || p.More != tt.wantMore || (p.Before != nil) != tt.wantBefore || (p.After != nil) != tt.wantAfter {
				t.Errorf("got %+v", p)
			}
			if size := len(p.Before) + len(p.After); size > 1200 {
				t.Errorf("the excerpt has %d bytes", size)
			}
		})
	}
}

func TestDiffLimitDetail(t *testing.T) {
	config := func(value string, moved int) RawFlow {
		var nodes []string
		for i := range 10 {
			nodes = append(nodes, fmt.Sprintf(`{"id":"n%d","type":"t","v":%q}`, i, value))
		}
		return RawFlow("[" + strings.Join(append(nodes, fmt.Sprintf(`{"id":"m","type":"t","x":%d}`, moved)), ",") + "]")
	}
	for _, tt := range []struct {
		name                 string
		maxNodes, maxBytes   int
		wantOmitted, wantHas int
	}{
		{"within both", 10, 1000, 0, 10},
		{"by nodes", 4, 1000, 6, 4},
		{"by bytes", 10, 30, 7, 3}, // each node uses 9 bytes: v, "aa" and "bb"
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := DiffFlows(config("aa", 1), config("bb", 2))
			omitted, has := d.LimitDetail(tt.maxNodes, tt.maxBytes), 0
			for _, c := range d.Changed {
				if len(c.Properties) > 0 {
					has++
				}
			}
			if omitted != tt.wantOmitted || has != tt.wantHas || len(d.Changed) != 11 {
				t.Errorf("omitted %d, with detail %d, changed %d; want %d, %d, 11", omitted, has, len(d.Changed), tt.wantOmitted, tt.wantHas)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
