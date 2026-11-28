package nodered

import (
	"encoding/json"
	"strings"
	"testing"
)

// sampleTab comes from edit_test.go via package-level const; it is a clean
// tab the validator should accept unchanged.
func TestValidateFlow_CleanTab(t *testing.T) {
	issues := ValidateFlow(RawFlow(sampleTab))
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues on a clean tab, got %d: %+v", len(issues), issues)
	}
}

func TestValidateFlow_DanglingWire(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":[["n2","ghost"]]},
	    {"id":"n2","type":"function","z":"tabA","x":260,"y":80,"wires":[]}
	  ]
	}`
	issues := ValidateFlow(RawFlow(bad))

	want := map[string]bool{"ghost": false}
	for _, issue := range issues {
		if issue.Kind == IssueDanglingWire && issue.Target == "ghost" {
			want["ghost"] = true
		}
	}
	for tgt, found := range want {
		if !found {
			t.Errorf("expected a dangling-wire issue targeting %q, got issues: %+v", tgt, issues)
		}
	}
}

func TestValidateFlow_DuplicateID(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":[]},
	    {"id":"n1","type":"debug","z":"tabA","x":260,"y":80,"wires":[]}
	  ]
	}`
	issues := ValidateFlow(RawFlow(bad))

	found := false
	for _, issue := range issues {
		if issue.Kind == IssueDuplicateID && issue.NodeID == "n1" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a duplicate-id issue for n1, got: %+v", issues)
	}
}

func TestValidateFlow_MissingXY(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"debug","z":"tabA","wires":[]}
	  ]
	}`
	issues := ValidateFlow(RawFlow(bad))

	found := false
	for _, issue := range issues {
		if issue.Kind == IssueMissingXY && issue.NodeID == "n1" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a missing-xy issue for n1, got: %+v", issues)
	}
}

func TestValidateFlow_MissingID(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"type":"debug","z":"tabA","x":100,"y":80,"wires":[]}
	  ]
	}`
	issues := ValidateFlow(RawFlow(bad))

	found := false
	for _, issue := range issues {
		if issue.Kind == IssueMissingID {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a missing-id issue, got: %+v", issues)
	}
}

// Issue kinds stay stable across changes: a model that learns to read
// "dangling_wire" must not have to relearn it after a refactor.
// validate_flow must not call a document clean while it carries a wire that
// can never deliver (issue #448): connect_nodes refuses to create one, and
// this report is what tells the operator which wire to remove. Both shapes
// validate_flow accepts are covered: a tab document and the flat GET /flows
// array.
func TestValidateFlow_ReportsImpossibleWires(t *testing.T) {
	assertImpossible := func(t *testing.T, issues []FlowIssue) {
		t.Helper()
		var got []FlowIssue
		for _, issue := range issues {
			if issue.Kind == IssueImpossibleWire {
				got = append(got, issue)
			}
		}
		if len(got) != 2 {
			t.Fatalf("expected the two impossible wires (src→dst, cfg→broker), got %+v", issues)
		}
		for _, issue := range got {
			if issue.NodeID == "src" && issue.Target == "dst" && strings.Contains(issue.Message, "no outputs") {
				continue
			}
			if issue.NodeID == "cfg" && issue.Target == "broker" && strings.Contains(issue.Message, "config") {
				continue
			}
			t.Errorf("unexpected impossible wire issue %+v", issue)
		}
	}
	tab := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"src","type":"debug","z":"tabA","x":1,"y":1,"wires":[["dst"]]},
	    {"id":"dst","type":"inject","z":"tabA","x":2,"y":2,"wires":[]},
	    {"id":"cfg","type":"function","z":"tabA","x":3,"y":3,"wires":[["broker"]]}
	  ],
	  "configs":[{"id":"broker","type":"mqtt-broker","z":"tabA"}]
	}`
	assertImpossible(t, ValidateFlow(RawFlow(tab)))
	flat := `[{"id":"tabA","type":"tab"},{"id":"src","type":"debug","z":"tabA","x":1,"y":1,"wires":[["dst"]]},{"id":"dst","type":"inject","z":"tabA","x":2,"y":2,"wires":[]},{"id":"cfg","type":"function","z":"tabA","x":3,"y":3,"wires":[["broker"]]},{"id":"broker","type":"mqtt-broker","z":"tabA"}]`
	assertImpossible(t, ValidateFlows(RawFlow(flat)))
}

// A wire into a node without inputs is reported like one from a node
// without outputs. The wires of a link out that carries links are the
// runtime's to recompute, so they are skipped here too.
func TestValidateFlow_ReportsAWireIntoANodeWithoutInputs(t *testing.T) {
	tab := `{"id":"tabA","nodes":[
	  {"id":"fn","type":"function","z":"tabA","x":1,"y":1,"wires":[["inj"]]},
	  {"id":"inj","type":"inject","z":"tabA","x":2,"y":2,"wires":[]},
	  {"id":"lo","type":"link out","z":"tabA","x":3,"y":3,"links":["inj"],"wires":[["inj"]]}
	]}`
	var got []FlowIssue
	for _, issue := range ValidateFlow(RawFlow(tab)) {
		if issue.Kind == IssueImpossibleWire {
			got = append(got, issue)
		}
	}
	if len(got) != 1 || got[0].NodeID != "fn" || got[0].Target != "inj" || !strings.Contains(got[0].Message, "no inputs") {
		t.Fatalf("expected exactly fn→inj reported without inputs, got %+v", got)
	}
}

// The write paths keep accepting a configuration that already carries an
// impossible wire: issue #448 scopes the refusal to connect_nodes and the
// report to validate_flow. If either guard starts refusing, this pins the
// change so it is a decision, not an accident.
func TestValidateFlow_ImpossibleWireIsNotADeploymentError(t *testing.T) {
	tab := `{"id":"tabA","nodes":[{"id":"src","type":"debug","z":"tabA","x":1,"y":1,"wires":[["dst"]]},{"id":"dst","type":"inject","z":"tabA","x":2,"y":2,"wires":[]}]}`
	if err := validateFlowWires(RawFlow(tab)); err != nil {
		t.Errorf("the single-tab write guard must not refuse an impossible wire: %v", err)
	}
	flat := `[{"id":"tabA","type":"tab"},{"id":"src","type":"debug","z":"tabA","x":1,"y":1,"wires":[["dst"]]},{"id":"dst","type":"inject","z":"tabA","x":2,"y":2,"wires":[]}]`
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(flat), &items); err != nil {
		t.Fatal(err)
	}
	if err := validateEffectiveConfig(items); err != nil {
		t.Errorf("the full deployment must keep accepting an impossible wire: %v", err)
	}
	var reported bool
	for _, issue := range ValidateFlows(RawFlow(flat)) {
		reported = reported || issue.Kind == IssueImpossibleWire
	}
	if !reported {
		t.Error("validate_flow must still report the impossible wire")
	}
}

func TestValidateFlow_IssueKindsAreStable(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"type":"debug","z":"tabA","x":100,"y":80,"wires":[]},
	    {"id":"x","type":"debug","z":"tabA","x":1,"y":1,"wires":[["ghost"]]},
	    {"id":"x","type":"debug","z":"tabA","x":2,"y":2,"wires":[]}
	  ]
	}`
	issues := ValidateFlow(RawFlow(bad))

	want := map[FlowIssueKind]bool{
		IssueMissingID:    false,
		IssueDanglingWire: false,
		IssueDuplicateID:  false,
	}
	for _, issue := range issues {
		if _, ok := want[issue.Kind]; ok {
			want[issue.Kind] = true
		}
	}
	for kind, found := range want {
		if !found {
			t.Errorf("expected at least one %q issue, got: %+v", kind, issues)
		}
	}
}

func TestValidateFlow_MalformedDocument(t *testing.T) {
	issues := ValidateFlow(RawFlow(`not json at all`))
	if len(issues) != 1 || issues[0].Kind != "invalid_document" {
		t.Errorf("expected one invalid_document issue, got: %+v", issues)
	}
}

// TestValidateFlow_FlagsStringTypedWires is the headline regression for
// issue #415: a node whose "wires" field is a JSON string instead of an
// array of arrays used to fall through a silent `continue` in the wire
// loop, leaving the corruption to be written to the runtime and breaking
// every later edit. The validator must surface an IssueInvalidWires
// entry that names the offending node and the JSON shape it actually
// saw, so the operator can fix it without re-parsing the document.
func TestValidateFlow_FlagsStringTypedWires(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":"not-an-array"}
	  ]
	}`
	issues := ValidateFlow(RawFlow(bad))

	found := false
	for _, issue := range issues {
		if issue.Kind != IssueInvalidWires {
			continue
		}
		if issue.NodeID != "n1" {
			t.Errorf("expected invalid-wires issue to point at n1, got %q (issues: %+v)", issue.NodeID, issues)
		}
		if !strings.Contains(issue.Message, "string") {
			t.Errorf("expected message to mention the JSON type encountered (string), got %q", issue.Message)
		}
		found = true
	}
	if !found {
		t.Errorf("expected an invalid-wires issue for n1, got: %+v", issues)
	}
}

// TestValidateFlow_FlagsOtherWrongShapes keeps the other branches of
// jsonTypeOf honest: a number/object/boolean in the wires slot is the
// same kind of corruption and must be reported the same way.
func TestValidateFlow_FlagsOtherWrongShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"number", `{"id":"t","nodes":[{"id":"n1","type":"t","x":1,"y":1,"wires":42}]}`},
		{"object", `{"id":"t","nodes":[{"id":"n1","type":"t","x":1,"y":1,"wires":{"a":"b"}}]}`},
		{"boolean", `{"id":"t","nodes":[{"id":"n1","type":"t","x":1,"y":1,"wires":true}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issues := ValidateFlow(RawFlow(tc.body))
			found := false
			for _, issue := range issues {
				if issue.Kind == IssueInvalidWires && issue.NodeID == "n1" {
					found = true
				}
			}
			if !found {
				t.Errorf("expected an invalid-wires issue for n1, got: %+v", issues)
			}
		})
	}
}

// TestValidateFlow_AcceptsProperlyShapedWires is the regression pin: a
// clean tab with proper wire arrays must continue to produce no issues,
// otherwise the new check is over-eager and rejects real flows.
func TestValidateFlow_AcceptsProperlyShapedWires(t *testing.T) {
	good := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":[["n2"]]},
	    {"id":"n2","type":"function","z":"tabA","x":260,"y":80,"func":"return msg;","outputs":1,"wires":[["n3"]]},
	    {"id":"n3","type":"debug","z":"tabA","x":420,"y":80,"wires":[]}
	  ],
	  "configs":[
	    {"id":"b1","type":"mqtt-broker","z":"tabA","name":"local","broker":"localhost","port":"1883"}
	  ]
	}`
	issues := ValidateFlow(RawFlow(good))
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues on properly-shaped wires, got %d: %+v", len(issues), issues)
	}
}

// TestValidateFlow_NullWiresIsNotAnIssue guards against the new check
// treating a legitimate "no wires" (the value is JSON null) as a
// rejection. Nodes opt out of wiring by writing wires:null; that is a
// valid shape and must not be flagged.
func TestValidateFlow_NullWiresIsNotAnIssue(t *testing.T) {
	good := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":null}
	  ]
	}`
	issues := ValidateFlow(RawFlow(good))
	if len(issues) != 0 {
		t.Fatalf("expected 0 issues when wires is JSON null, got %d: %+v", len(issues), issues)
	}
}

// The write-path guard now delegates to ValidateFlow. The error string
// callers have always relied on ("node X wires to unknown node Y") must
// survive the refactor.
func TestValidateFlowWires_WritePathStillWorks(t *testing.T) {
	bad := `{
	  "id":"tabA","label":"Home",
	  "nodes":[
	    {"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":[["ghost"]]}
	  ]
	}`
	err := validateFlowWires(RawFlow(bad))
	if err == nil {
		t.Fatal("expected validateFlowWires to refuse a dangling wire, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, `"n1"`) || !strings.Contains(msg, `"ghost"`) {
		t.Errorf("expected error to name both endpoints, got: %v", err)
	}
}

// Empty issues slice is non-nil so json.Marshal produces "issues":[] and
// not "issues":null. Small detail, but models keying off the field
// notice.
func TestValidateFlow_EmptyIsNonNil(t *testing.T) {
	issues := ValidateFlow(RawFlow(sampleTab))
	if issues == nil {
		t.Fatal("expected non-nil empty slice")
	}
	out, err := json.Marshal(issues)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(out) != "[]" {
		t.Errorf("expected `[]`, got %q", string(out))
	}
}

// TestValidateFlow_BadZ covers issue #99 on the read-only validator: a
// node whose z references a tab or node that does not exist in this
// document must be flagged with IssueBadZ. The flag is what the
// validate_flow tool reports to the model, and the same flag is what the
// update_flow / set_flows write path rejects via validateFlowWires.
func TestValidateFlow_BadZ(t *testing.T) {
	bad := `{
		"id":"tabA","label":"Home",
		"nodes":[
			{"id":"n1","type":"inject","z":"ghost","x":100,"y":80,"wires":[]}
		]
	}`
	issues := ValidateFlow(RawFlow(bad))

	found := false
	for _, issue := range issues {
		if issue.Kind != IssueBadZ {
			continue
		}
		if issue.NodeID != "n1" {
			t.Errorf("expected bad_z issue to point at n1, got %q (issues: %+v)", issue.NodeID, issues)
		}
		if !strings.Contains(issue.Message, `z="ghost"`) {
			t.Errorf("expected message to name the bad z, got %q", issue.Message)
		}
		found = true
	}
	if !found {
		t.Errorf("expected an IssueBadZ for n1, got: %+v", issues)
	}
}

// TestValidateFlow_ProvisionalZOnCreateShape covers issue #452: a tab
// document that declares no tab id of its own is the shape create_flow
// takes. Node-RED assigns the new tab id on POST and rewrites every z to
// match (see validateZRefsInFlow), so the z such a document carries is
// provisional and must not be reported as bad_z. The validator used to
// compare it against the empty tab id and announce "the runtime will
// crash" for a document that deploys fine.
func TestValidateFlow_ProvisionalZOnCreateShape(t *testing.T) {
	cases := map[string]string{
		"no tab id": `{
			"label":"Home",
			"nodes":[
				{"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":[]}
			]
		}`,
		"empty tab id": `{
			"id":"","label":"Home",
			"nodes":[
				{"id":"n1","type":"inject","z":"tabA","x":100,"y":80,"wires":[]}
			]
		}`,
		"config node": `{
			"label":"Home",
			"nodes":[
				{"id":"n1","type":"mqtt in","z":"tabA","x":100,"y":80,"wires":[]}
			],
			"configs":[
				{"id":"b1","type":"mqtt-broker","z":"tabA","broker":"localhost"}
			]
		}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			issues := ValidateFlow(RawFlow(body))
			if len(issues) != 0 {
				t.Fatalf("expected a provisional z to produce no issues, got %d: %+v", len(issues), issues)
			}
		})
	}
}

// TestValidateFlow_BadZAlsoRejectedByWritePath is the wire-up test for
// issue #99: the validator and the update_flow write path must agree, so
// a flow the validator flags must also be refused by validateZRefsInFlow
// (which is what update_flowLocked calls before HTTP). Returns nil for
// create_flow, since Node-RED assigns the new tab id on POST and the
// caller cannot know it in advance.
func TestValidateFlow_BadZAlsoRejectedByWritePath(t *testing.T) {
	bad := `{
		"id":"tabA","label":"Home",
		"nodes":[
			{"id":"n1","type":"inject","z":"ghost","x":100,"y":80,"wires":[]}
		]
	}`
	// update_flow path: the supplied tab id is "tabA"; the node's z
	// "ghost" names neither that tab nor an existing node.
	err := validateZRefsInFlow(RawFlow(bad), "tabA")
	if err == nil {
		t.Fatal("expected validateZRefsInFlow to refuse a bad z, got nil")
	}
	if !strings.Contains(err.Error(), `z="ghost"`) {
		t.Errorf("expected error to name the bad z, got: %v", err)
	}
	// create_flow path: validateZRefsInFlow is not called, so the same
	// payload does not fail at this guard. Node-RED assigns the tab id
	// on POST and rewrites z to match — the z-check is only meaningful
	// when the tab id is known up front.
}

// SetDisabledInFlow round-trips: a tab read from the runtime, flipped to
// disabled, encoded back. The only field that changed is "disabled".
func TestSetDisabledInFlow_FlipsAndRoundtrips(t *testing.T) {
	got, err := SetDisabledInFlow(RawFlow(sampleTab), true)
	if err != nil {
		t.Fatalf("SetDisabledInFlow(true): %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if doc["disabled"] != true {
		t.Errorf("expected disabled=true, got %v", doc["disabled"])
	}
	// sampleTab's other top-level fields survive the round-trip.
	for _, key := range []string{"id", "label", "nodes", "configs"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("expected %q to survive the round-trip, got: %v", key, doc)
		}
	}

	// Re-enable: disabled becomes false.
	got, err = SetDisabledInFlow(RawFlow(sampleTab), false)
	if err != nil {
		t.Fatalf("SetDisabledInFlow(false): %v", err)
	}
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if doc["disabled"] != false {
		t.Errorf("expected disabled=false, got %v", doc["disabled"])
	}
}

// SetDisabledInFlow on a malformed document returns an error rather than
// silently producing a half-tab.
func TestSetDisabledInFlow_MalformedDocument(t *testing.T) {
	if _, err := SetDisabledInFlow(RawFlow(`not json`), true); err == nil {
		t.Fatal("expected an error on malformed input, got nil")
	}
}
