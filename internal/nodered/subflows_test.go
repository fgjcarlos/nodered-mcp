package nodered

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

// globalSubflowsBody is the shape /flow/global returns. Reused as
// the "before" snapshot in tests that exercise the fetch-modify-PUT
// pattern, so the tests can read whatever is in the body's
// subflows/configs and confirm the helper preserves them.
const globalSubflowsBody = `{
	"id":"global",
	"subflows":[
		{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[]}
	],
	"configs":[
		{"id":"cfg_x","type":"some-config","name":"X"}
	]
}`

// emptyGlobalSubflowsBody is the body for a fresh instance with no
// subflows defined yet.
const emptyGlobalSubflowsBody = `{"id":"global"}`

// sfADefinition is the subflow definition the runtime serves in the same
// flat array as the tabs and their nodes (GET /flows).
var sfADefinition = json.RawMessage(`{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[]}`)

// TestListSubflows_Success covers the happy path: a global envelope
// with one subflow, and the helper extracts it as a one-element
// slice without dropping fields.
func TestListSubflows_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/flow/global" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(globalSubflowsBody))
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	list, err := c.ListSubflows(context.Background())
	if err != nil {
		t.Fatalf("ListSubflows: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 subflow, got %d", len(list))
	}
	// The subflow item must preserve the original fields.
	if !strings.Contains(string(list[0]), `"id":"sf_a"`) {
		t.Errorf("subflow missing id field: %s", list[0])
	}
	if !strings.Contains(string(list[0]), `"type":"subflow"`) {
		t.Errorf("subflow missing type field: %s", list[0])
	}
}

// TestListSubflows_Empty covers a fresh instance: the envelope has no
// subflows key, the helper returns an empty (non-nil) slice so the
// caller can iterate without nil-checking.
func TestListSubflows_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(emptyGlobalSubflowsBody))
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	list, err := c.ListSubflows(context.Background())
	if err != nil {
		t.Fatalf("ListSubflows: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected 0 subflows, got %d", len(list))
	}
}

// TestGetSubflow_Hit returns the matching subflow from the global
// envelope, with every field preserved.
func TestGetSubflow_Hit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(globalSubflowsBody))
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	raw, err := c.GetSubflow(context.Background(), "sf_a")
	if err != nil {
		t.Fatalf("GetSubflow: %v", err)
	}
	if !strings.Contains(string(raw), `"id":"sf_a"`) {
		t.Errorf("expected id in body, got %s", raw)
	}
	if !strings.Contains(string(raw), `"name":"A"`) {
		t.Errorf("expected name in body, got %s", raw)
	}
}

// TestGetSubflow_Miss surfaces a 404-shaped error so callers can
// distinguish "no such subflow" from "transient lookup failure".
func TestGetSubflow_Miss(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(globalSubflowsBody))
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	_, err := c.GetSubflow(context.Background(), "sf_missing")
	if err == nil {
		t.Fatal("expected error for missing subflow, got nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 404 {
		t.Errorf("expected *APIError 404, got %T: %v", err, err)
	}
}

// TestGetSubflow_EmptyID is the validation guard.
func TestGetSubflow_EmptyID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server should not be called for empty id")
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	if _, err := c.GetSubflow(context.Background(), ""); err == nil {
		t.Fatal("expected validation error, got nil")
	}
}

// TestCreateSubflow_Appends covers the fetch-modify-PUT path: the
// helper reads the current subflows, appends, and writes back. The
// mock verifies that the PUT body contains both the existing
// subflow and the new one (so the write does not silently nuke the
// existing set), and that the response echoes the new subflow.
func TestCreateSubflow_Appends(t *testing.T) {
	var (
		mu        sync.Mutex
		putBody   []byte
		getCalled int
		putCalled int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/flow/global":
			if r.Method == "GET" {
				getCalled++
				_, _ = w.Write([]byte(strings.Replace(globalSubflowsBody,
					`{"id":"cfg_x","type":"some-config","name":"X"}`,
					`{"id":"broker1","type":"mqtt-broker","name":"Unused","_users":[],"_custom":{"_users":["keep"]}}`, 1)))
				return
			}
			if r.Method == "PUT" {
				putCalled++
				putBody, _ = io.ReadAll(r.Body)
				// Echo the new subflow so the caller's response
				// has a valid shape.
				var sent struct {
					Subflows []json.RawMessage `json:"subflows"`
				}
				_ = json.Unmarshal(putBody, &sent)
				out, _ := json.Marshal(sent.Subflows[len(sent.Subflows)-1])
				_, _ = w.Write(out)
				return
			}
		case "/flows":
			// Backup snapshot fetch. Serve a minimal flat array
			// so snapshotFlows has something to write to disk.
			_, _ = w.Write([]byte(`[{"id":"placeholder","type":"tab","label":"x","nodes":[]}]`))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)

	newSF := json.RawMessage(`{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"env":[],"nodes":[]}`)
	created, err := c.CreateSubflow(context.Background(), newSF)
	if err != nil {
		t.Fatalf("CreateSubflow: %v", err)
	}
	if !strings.Contains(string(created), `"id":"sf_b"`) {
		t.Errorf("expected new subflow id in response, got %s", created)
	}
	if getCalled != 1 {
		t.Errorf("expected 1 GET /flow/global (the read step), got %d", getCalled)
	}
	if putCalled != 1 {
		t.Errorf("expected 1 PUT /flow/global, got %d", putCalled)
	}
	// The PUT body must carry BOTH the existing and the new subflow:
	// the helper's contract is that create does not nuke what's
	// there. Both ids must be present.
	if !strings.Contains(string(putBody), `"id":"sf_a"`) {
		t.Errorf("PUT body dropped the existing subflow: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"id":"sf_b"`) {
		t.Errorf("PUT body missing the new subflow: %s", putBody)
	}
	var sent struct {
		Configs []map[string]json.RawMessage `json:"configs"`
	}
	if err := json.Unmarshal(putBody, &sent); err != nil || len(sent.Configs) != 1 {
		t.Fatalf("expected one config in PUT body, got %s (decode error: %v)", putBody, err)
	}
	broker := sent.Configs[0]
	if len(broker) != 4 || string(broker["id"]) != `"broker1"` || string(broker["type"]) != `"mqtt-broker"` ||
		string(broker["name"]) != `"Unused"` || string(broker["_custom"]) != `{"_users":["keep"]}` {
		t.Errorf("PUT should remove only the broker's runtime metadata: %s", putBody)
	}
}

// TestCreateSubflow_DuplicateID fails closed: a subflow with the
// same id is already there, so the helper refuses and surfaces a
// clear error rather than silently overwriting.
func TestCreateSubflow_DuplicateID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flow/global" && r.Method == "GET" {
			_, _ = w.Write([]byte(globalSubflowsBody))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	dup := json.RawMessage(`{"id":"sf_a","type":"subflow","name":"A2","in":[],"out":[],"env":[],"nodes":[]}`)
	_, err := c.CreateSubflow(context.Background(), dup)
	if err == nil {
		t.Fatal("expected duplicate-id error, got nil")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("error should mention the existing id, got %v", err)
	}
}

// TestCreateSubflow_RejectsEmptyID covers the validation guard.
func TestCreateSubflow_RejectsEmptyID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server should not be called for invalid subflow")
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	_, err := c.CreateSubflow(context.Background(), json.RawMessage(`{"name":"oops"}`))
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
}

// TestUpdateSubflow_Replaces covers the fetch-modify-PUT path: the
// helper reads the current subflows, swaps the named one, and
// writes back. The PUT body must carry the new content under the
// same id and keep every other subflow.
func TestUpdateSubflow_Replaces(t *testing.T) {
	var putBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flow/global":
			if r.Method == "GET" {
				_, _ = w.Write([]byte(globalSubflowsBody))
				return
			}
			if r.Method == "PUT" {
				putBody, _ = io.ReadAll(r.Body)
				_, _ = w.Write([]byte(`{"id":"sf_a"}`))
				return
			}
		case "/flows":
			_, _ = w.Write([]byte(`[{"id":"placeholder","type":"tab","label":"x","nodes":[]}]`))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)

	updated := json.RawMessage(`{"id":"sf_a","type":"subflow","name":"A-renamed","in":[],"out":[],"env":[],"nodes":[]}`)
	if err := c.UpdateSubflow(context.Background(), "sf_a", updated, false); err != nil {
		t.Fatalf("UpdateSubflow: %v", err)
	}
	if !strings.Contains(string(putBody), `{"id":"cfg_x","type":"some-config","name":"X"}`) {
		t.Errorf("PUT body lost or changed the existing config: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"name":"A-renamed"`) {
		t.Errorf("PUT body did not carry the updated name: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"id":"sf_a"`) {
		t.Errorf("PUT body lost the id: %s", putBody)
	}
}

// TestUpdateSubflow_NotFound surfaces a 404-shaped error.
func TestUpdateSubflow_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flow/global" && r.Method == "GET" {
			_, _ = w.Write([]byte(globalSubflowsBody))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	body := json.RawMessage(`{"id":"sf_missing","type":"subflow","name":"X","in":[],"out":[],"env":[],"nodes":[]}`)
	err := c.UpdateSubflow(context.Background(), "sf_missing", body, false)
	if err == nil {
		t.Fatal("expected not-found error, got nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 404 {
		t.Errorf("expected *APIError 404, got %T: %v", err, err)
	}
}

// TestUpdateSubflow_BodyIDMismatch refuses a body whose id does not
// match the path id; the editor does the same, and the runtime
// would otherwise see two definitions with different ids.
func TestUpdateSubflow_BodyIDMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flow/global" && r.Method == "GET" {
			_, _ = w.Write([]byte(globalSubflowsBody))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	body := json.RawMessage(`{"id":"sf_other","type":"subflow","name":"X","in":[],"out":[],"env":[],"nodes":[]}`)
	err := c.UpdateSubflow(context.Background(), "sf_a", body, false)
	if err == nil {
		t.Fatal("expected id-mismatch error, got nil")
	}
	if !strings.Contains(err.Error(), "id in body") {
		t.Errorf("error should explain the mismatch, got %v", err)
	}
}

// TestDeleteSubflow_Removes covers the fetch-modify-PUT path: the
// helper reads, drops the named entry, and writes back the rest.
// The PUT body must NOT carry the deleted id.
func TestDeleteSubflow_Removes(t *testing.T) {
	var putBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flow/global":
			if r.Method == "GET" {
				_, _ = w.Write([]byte(globalSubflowsBody))
				return
			}
			if r.Method == "PUT" {
				putBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		case "/flows":
			_, _ = w.Write([]byte(`[{"id":"placeholder","type":"tab","label":"x","nodes":[]}]`))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	if err := c.DeleteSubflow(context.Background(), "sf_a"); err != nil {
		t.Fatalf("DeleteSubflow: %v", err)
	}
	if strings.Contains(string(putBody), `"id":"sf_a"`) {
		t.Errorf("PUT body still carries the deleted subflow: %s", putBody)
	}
	if !strings.Contains(string(putBody), `{"id":"cfg_x","type":"some-config","name":"X"}`) {
		t.Errorf("PUT body lost or changed the existing config: %s", putBody)
	}
}

// TestDeleteSubflow_NotFound surfaces a 404-shaped error.
func TestDeleteSubflow_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flow/global" && r.Method == "GET" {
			_, _ = w.Write([]byte(globalSubflowsBody))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_missing")
	if err == nil {
		t.Fatal("expected not-found error, got nil")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 404 {
		t.Errorf("expected *APIError 404, got %T: %v", err, err)
	}
}

// TestDeleteSubflow_RefusesWhileInstanceInTab is the regression test
// for issue #332: deleting a definition that a flow tab still
// instances left the runtime with a node pointing at a missing type,
// and the next deploy logged "Waiting for missing types to be
// registered".
//
// The delete must be refused, with the dependency named, and nothing
// may be written: no PUT to /flow/global, no backup.
func TestDeleteSubflow_RefusesWhileInstanceInTab(t *testing.T) {
	var putGlobal bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// A tab holding one instance of sf_a.
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"inst1","type":"subflow:sf_a","z":"tab1","x":140,"y":140}
			]`))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putGlobal = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused while sf_a is in use, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if inUse.ID != "sf_a" {
		t.Errorf("error names subflow %q, want sf_a", inUse.ID)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	ref := inUse.Refs[0]
	if ref.Owner != "tab1" || ref.OwnerKind != "tab" || ref.NodeID != "inst1" {
		t.Errorf("unexpected reference: %+v", ref)
	}
	// The message has to name the dependency, not just refuse.
	msg := err.Error()
	for _, want := range []string{"sf_a", "inst1", "tab1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message does not mention %q: %s", want, msg)
		}
	}
	if putGlobal {
		t.Error("the definition was written despite being in use")
	}
}

// TestDeleteSubflow_RefusesWhileInstanceNestedInSubflow covers the
// second shape an instance can take: a node of type "subflow:<id>"
// living inside another subflow's definition rather than in a tab.
// Removing the definition would break the outer subflow the same way.
func TestDeleteSubflow_RefusesWhileInstanceNestedInSubflow(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[]},
			{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"env":[],"nodes":[
				{"id":"nested1","type":"subflow:sf_a","x":140,"y":140}
			]}
		],
		"configs":[]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[{"id":"tab1","type":"tab","label":"Home"}]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused while sf_a is nested in sf_b, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	ref := inUse.Refs[0]
	if ref.Owner != "sf_b" || ref.OwnerKind != "subflow" || ref.NodeID != "nested1" {
		t.Errorf("unexpected reference: %+v", ref)
	}
}

// TestDeleteSubflow_RefusalListsEveryReference: an operator who has
// to delete one instance, retry, and find the next one has a much
// worse time than one handed the full list. Every reference is
// reported at once.
func TestDeleteSubflow_RefusalListsEveryReference(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"inst1","type":"subflow:sf_a","z":"tab1","x":140,"y":140},
				{"id":"tab2","type":"tab","label":"Other"},
				{"id":"inst2","type":"subflow:sf_a","z":"tab2","x":140,"y":140}
			]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 2 {
		t.Fatalf("expected 2 references, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	msg := err.Error()
	for _, want := range []string{"inst1", "tab1", "inst2", "tab2"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message does not mention %q: %s", want, msg)
		}
	}
}

// TestDeleteSubflow_AllowsWhenNothingInstancesIt is the other half of
// the contract: a definition no flow instances is still deletable, and
// the runtime keeps working. The delete must reach the runtime.
func TestDeleteSubflow_AllowsWhenNothingInstancesIt(t *testing.T) {
	var putGlobal bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// A tab with an unrelated node and an instance of another
			// subflow: neither is a reference to sf_a.
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"n1","type":"inject","z":"tab1","x":140,"y":140},
				{"id":"inst1","type":"subflow:sf_other","z":"tab1","x":140,"y":140}
			]`))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putGlobal = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	if err := c.DeleteSubflow(context.Background(), "sf_a"); err != nil {
		t.Fatalf("DeleteSubflow: %v", err)
	}
	if !putGlobal {
		t.Error("the definition was not written to the runtime")
	}
}

// TestInstantiateSubflow_HappyPath: the helper reads the target
// tab, adds an instance node of type "subflow:<id>" with the
// supplied x/y/name, and writes the tab back. Verifies the final
// PUT body carries the instance node AND preserves the rest of
// the tab.
func TestInstantiateSubflow_HappyPath(t *testing.T) {
	var (
		mu       sync.Mutex
		putBody  []byte
		getPath  string
		putPath  string
		flowBody = []byte(`{
			"id":"tab_x","label":"X","nodes":[
				{"id":"n1","type":"inject","z":"tab_x","x":140,"y":140,"wires":[[]]}
			]
		}`)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			// subflow lookup: present, so InstantiateSubflow
			// does not bail at the GetSubflow precheck.
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flow/tab_x":
			getPath = r.URL.Path
			_, _ = w.Write(flowBody)
		case r.Method == "POST" && r.URL.Path == "/flows":
			putPath = r.URL.Path
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && r.URL.Path == "/flows":
			// The runtime serves the subflow definition in the same
			// flat array as the tabs, so the fixture carries it.
			getPath = r.URL.Path
			_, _ = w.Write(testRevisionedTabWith(t, string(flowBody), sfADefinition))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)

	// A subflow without outputs takes no wires port (issue #451), so the
	// happy path carries none.
	params := json.RawMessage(`{"id":"inst_1","name":"first","x":300,"y":300}`)
	created, err := c.InstantiateSubflow(context.Background(), "tab_x", "sf_a", params)
	if err != nil {
		t.Fatalf("InstantiateSubflow: %v", err)
	}
	// The read step is the revisioned snapshot the deployment is built on
	// (issue #345): the base of the edit and the revision come from the
	// same response, so a change that lands in between is refused with a
	// conflict instead of being overwritten.
	if getPath != "/flows" {
		t.Errorf("expected GET /flows for the read step, got %q", getPath)
	}
	if putPath != "/flows" {
		t.Errorf("expected POST /flows for the write, got %q", putPath)
	}
	// The returned node must carry the runtime-required fields set
	// by the helper regardless of the caller's payload.
	if !strings.Contains(string(created), `"type":"subflow:sf_a"`) {
		t.Errorf("instance missing the subflow:<id> type: %s", created)
	}
	if !strings.Contains(string(created), `"z":"tab_x"`) {
		t.Errorf("instance missing the owning tab z: %s", created)
	}
	// The PUT body must preserve the existing node (n1) and add the
	// new instance.
	if !strings.Contains(string(putBody), `"id":"n1"`) {
		t.Errorf("PUT body lost the existing node: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"id":"inst_1"`) {
		t.Errorf("PUT body missing the new instance: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"type":"subflow:sf_a"`) {
		t.Errorf("PUT body missing the subflow:<id> type: %s", putBody)
	}
}

// TestInstantiateSubflow_NoParams covers the no-params path: the
// helper still produces a valid instance with the runtime-required
// fields filled in and sensible defaults for x/y.
func TestInstantiateSubflow_NoParams(t *testing.T) {
	var putBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flow/tab_x":
			_, _ = w.Write([]byte(`{"id":"tab_x","label":"X","nodes":[]}`))
		case r.Method == "POST" && r.URL.Path == "/flows":
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write(testRevisionedTabWith(t, `{"id":"tab_x","label":"X","nodes":[]}`, sfADefinition))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	if _, err := c.InstantiateSubflow(context.Background(), "tab_x", "sf_a", nil); err != nil {
		t.Fatalf("InstantiateSubflow: %v", err)
	}
	// Default canvas coords must be present, otherwise the runtime
	// files the node into configs and the instance never deploys.
	if !strings.Contains(string(putBody), `"x":140`) {
		t.Errorf("PUT body missing default x coord: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"y":140`) {
		t.Errorf("PUT body missing default y coord: %s", putBody)
	}
	if !strings.Contains(string(putBody), `"type":"subflow:sf_a"`) {
		t.Errorf("PUT body missing the subflow:<id> type: %s", putBody)
	}
}

// TestInstantiateSubflow_UnknownSubflow pre-flights the subflow
// existence check: a missing subflow must fail the call BEFORE the
// target tab is read, so a typo from the caller is loud and the
// tab is not touched.
func TestInstantiateSubflow_UnknownSubflow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/flow/global" && r.Method == "GET" {
			_, _ = w.Write([]byte(globalSubflowsBody))
			return
		}
		t.Errorf("unexpected %s %s — should have bailed before any other call", r.Method, r.URL.Path)
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	_, err := c.InstantiateSubflow(context.Background(), "tab_x", "sf_missing", nil)
	if err == nil {
		t.Fatal("expected error for missing subflow, got nil")
	}
}

// TestInstantiateSubflow_RejectsEmptyIDs covers the validation
// guards on both flow_id and subflow_id.
func TestInstantiateSubflow_RejectsEmptyIDs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("server should not be called for empty ids")
	}))
	t.Cleanup(srv.Close)

	c, _ := newTestClient(t, nil)
	c.baseURL = srv.URL

	if _, err := c.InstantiateSubflow(context.Background(), "", "sf_a", nil); err == nil {
		t.Error("expected validation error for empty flow id")
	}
	if _, err := c.InstantiateSubflow(context.Background(), "tab_x", "", nil); err == nil {
		t.Error("expected validation error for empty subflow id")
	}
}

// TestSubflowCRUD_EndToEnd is the round-trip test from the issue:
// create a subflow, then instantiate it, then confirm the instance
// appears in the target tab. The mock serves /flow/global for the
// subflow list and /flow/<tab> for the tab, and tracks every call
// so a regression that drops one of the steps fails loud.
func TestSubflowCRUD_EndToEnd(t *testing.T) {
	var (
		mu          sync.Mutex
		tab         = []byte(`{"id":"tab_app","label":"App","nodes":[]}`)
		putTabBody  []byte
		putGlobBody []byte
	)
	refreshTab := func() []byte {
		// Build a flat flow that the mock can serve as the live
		// tab. The current state of tab is what AddNode will
		// rewrite; we just keep a snapshot for the GET handler.
		out := make([]byte, len(tab))
		copy(out, tab)
		return out
	}
	ingestTabPut := func(body []byte) {
		tab = testNestedDeployment(t, body, "tab_app")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/flows":
			// Revisioned deployment base and backup.
			// The runtime serves the subflow definition in the same
			// flat array as the tabs, so the fixture carries it.
			_, _ = w.Write(testRevisionedTabWith(t, string(refreshTab()),
				json.RawMessage(`{"id":"sf_round","type":"subflow","name":"Round-trip","in":[],"out":[]}`)))
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			// Initial state: no subflows. After CreateSubflow, the
			// next GET sees the new one because the mock reads
			// from the putGlobBody it captured last.
			if putGlobBody != nil {
				_, _ = w.Write(putGlobBody)
				return
			}
			_, _ = w.Write([]byte(emptyGlobalSubflowsBody))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putGlobBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && r.URL.Path == "/flow/tab_app":
			_, _ = w.Write(refreshTab())
		case r.Method == "POST" && r.URL.Path == "/flows":
			putTabBody, _ = io.ReadAll(r.Body)
			ingestTabPut(putTabBody)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	ctx := context.Background()

	// Step 1: create a subflow.
	created, err := c.CreateSubflow(ctx, json.RawMessage(`{
		"id":"sf_round","type":"subflow","name":"Round-trip",
		"in":[],"out":[],"env":[],"nodes":[]
	}`))
	if err != nil {
		t.Fatalf("CreateSubflow: %v", err)
	}
	if !strings.Contains(string(created), `"id":"sf_round"`) {
		t.Errorf("CreateSubflow: returned body missing id: %s", created)
	}

	// Step 2: instantiate it into the tab.
	if _, err := c.InstantiateSubflow(ctx, "tab_app", "sf_round", json.RawMessage(`{"id":"inst_1","x":200,"y":200}`)); err != nil {
		t.Fatalf("InstantiateSubflow: %v", err)
	}

	// Step 3: confirm the instance is in the live tab.
	list, err := c.ListSubflows(ctx)
	if err != nil {
		t.Fatalf("ListSubflows: %v", err)
	}
	if len(list) != 1 || !strings.Contains(string(list[0]), `"id":"sf_round"`) {
		t.Errorf("ListSubflows: expected the round-trip subflow, got %s", list)
	}
	// Decode the latest tab body and look for the instance node.
	var tabDoc struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(tab, &tabDoc); err != nil {
		t.Fatalf("decoding tab: %v", err)
	}
	found := false
	for _, n := range tabDoc.Nodes {
		if n["id"] == "inst_1" {
			found = true
			if n["type"] != "subflow:sf_round" {
				t.Errorf("instance type=%v, want subflow:sf_round", n["type"])
			}
			if n["z"] != "tab_app" {
				t.Errorf("instance z=%v, want tab_app", n["z"])
			}
		}
	}
	if !found {
		t.Errorf("instance node not in tab: %s", tab)
	}

	// Step 4: deleting the subflow while the instance is live must be
	// refused. The instance would be left pointing at a missing type,
	// and the runtime would not deploy the affected flows.
	err = c.DeleteSubflow(ctx, "sf_round")
	if err == nil {
		t.Fatal("expected the delete to be refused while the subflow is instantiated, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].NodeID != "inst_1" || inUse.Refs[0].Owner != "tab_app" {
		t.Errorf("unexpected reference: %+v", inUse.Refs[0])
	}

	// Step 5: remove the instance, and the definition goes away.
	if err := c.DeleteNode(ctx, "tab_app", "inst_1"); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	if err := c.DeleteSubflow(ctx, "sf_round"); err != nil {
		t.Fatalf("DeleteSubflow: %v", err)
	}
	list, err = c.ListSubflows(ctx)
	if err != nil {
		t.Fatalf("ListSubflows (after delete): %v", err)
	}
	if len(list) != 0 {
		t.Errorf("expected 0 subflows after delete, got %d", len(list))
	}
}

// TestDeleteSubflow_RefusesWhenInstanceHasNonStringID: a flow
// configuration written by something other than this client can carry
// a non-string id. Decoding the whole entry into a struct of string
// fields drops the entry on the first non-string value, which would
// hide a real instance and let the definition be deleted — the exact
// failure the guard exists to prevent. The instance is still an
// instance, so the delete is refused.
func TestDeleteSubflow_RefusesWhenInstanceHasNonStringID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":123,"type":"subflow:sf_a","z":"tab1","x":140,"y":140}
			]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused for an instance with a non-string id, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].Owner != "tab1" {
		t.Errorf("unexpected owner: %+v", inUse.Refs[0])
	}
}

// TestDeleteSubflow_RefusesWhenInstanceHasNonStringZ: the same
// tolerance for the owner field. The owner cannot be named, but the
// instance is real, so the delete is refused and the owner is
// reported as unknown rather than guessed.
func TestDeleteSubflow_RefusesWhenInstanceHasNonStringZ(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"inst1","type":"subflow:sf_a","z":99,"x":140,"y":140}
			]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused for an instance with a non-string z, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].OwnerKind != SubflowOwnerUnknown {
		t.Errorf("owner kind = %q, want %q", inUse.Refs[0].OwnerKind, SubflowOwnerUnknown)
	}
}

// TestDeleteSubflow_RefusesWhenInstanceNestedInDefinitionConfigs: a
// subflow definition carries two member collections, "nodes" and
// "configs". An instance with no canvas coordinates is filed in
// "configs", and the runtime resolves its type just the same.
func TestDeleteSubflow_RefusesWhenInstanceNestedInDefinitionConfigs(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[],"configs":[]},
			{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"env":[],"nodes":[],"configs":[
				{"id":"nested_cfg","type":"subflow:sf_a","z":"sf_b"}
			]}
		],
		"configs":[]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// The flat view carries no instance at all: only the
			// definition scan can see this one.
			_, _ = w.Write([]byte(`[{"id":"tab1","type":"tab","label":"Home"}]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused for an instance nested in a definition's configs, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	ref := inUse.Refs[0]
	if ref.Owner != "sf_b" || ref.OwnerKind != SubflowOwnerSubflow || ref.NodeID != "nested_cfg" {
		t.Errorf("unexpected reference: %+v", ref)
	}
}

// TestDeleteSubflow_NamesTheUnreadableDefinition: a definition whose
// member collections cannot be read cannot be checked for references,
// so the delete is refused. The message has to name both the
// definition that is broken and the one that was asked for,
// otherwise the operator cannot tell which one to repair.
func TestDeleteSubflow_NamesTheUnreadableDefinition(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[]},
			{"id":"sf_broken","type":"subflow","name":"Broken","nodes":"not-an-array"}
		],
		"configs":[]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[{"id":"tab1","type":"tab","label":"Home"}]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused when a definition cannot be checked, got nil")
	}
	msg := err.Error()
	for _, want := range []string{"sf_broken", "sf_a"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message does not mention %q: %s", want, msg)
		}
	}
}

// TestDeleteSubflow_AllowsSelfInstantiatingDefinition: a definition
// that contains an instance of itself is not a reference to itself —
// the instance goes away with the definition, and the runtime does not
// report a missing type. Refusing would make the definition
// impossible to delete, with advice that cannot be followed.
func TestDeleteSubflow_AllowsSelfInstantiatingDefinition(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[
				{"id":"n1","type":"subflow:sf_a","z":"sf_a","x":140,"y":140}
			],"configs":[]}
		],
		"configs":[]
	}`
	var putGlobal bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"n1","type":"subflow:sf_a","z":"sf_a","x":140,"y":140}
			]`))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putGlobal = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	if err := c.DeleteSubflow(context.Background(), "sf_a"); err != nil {
		t.Fatalf("DeleteSubflow: %v", err)
	}
	if !putGlobal {
		t.Error("the definition was not written to the runtime")
	}
}

// TestDeleteSubflow_ReportsAnInstanceOnlyOnce: the same instance can
// be seen by both scans — the definition scan and the flat /flows
// scan. It must be reported once, with one owner, not twice with
// contradictory owners.
func TestDeleteSubflow_ReportsAnInstanceOnlyOnce(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[]},
			{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"env":[],"nodes":[
				{"id":"n1","type":"subflow:sf_a","z":"sf_b","x":140,"y":140}
			],"configs":[]}
		],
		"configs":[]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// The owning subflow is not named in the flat view, so
			// this scan cannot tell the owner kind on its own.
			_, _ = w.Write([]byte(`[{"id":"n1","type":"subflow:sf_a","z":"sf_b","x":140,"y":140}]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference for one instance, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].OwnerKind != SubflowOwnerSubflow || inUse.Refs[0].Owner != "sf_b" {
		t.Errorf("unexpected reference: %+v", inUse.Refs[0])
	}
}

// TestDeleteSubflow_ReportsOwnerlessInstanceAsGlobal: an instance
// with no "z" lives at global scope. Reporting it as "in tab \"\"" is
// unreadable, so the owner is named as the global configuration.
func TestDeleteSubflow_ReportsOwnerlessInstanceAsGlobal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[{"id":"i1","type":"subflow:sf_a"}]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].OwnerKind != SubflowOwnerGlobal {
		t.Errorf("owner kind = %q, want %q", inUse.Refs[0].OwnerKind, SubflowOwnerGlobal)
	}
	if !strings.Contains(err.Error(), "global configuration") {
		t.Errorf("error message does not name the global configuration: %s", err.Error())
	}
}

// TestDeleteSubflow_RefusesWhenTabSharesTheDefinitionID: tabs and
// subflow definitions live in separate id maps inside the runtime, so
// a tab can carry the same id as a definition. The owner of a node is
// resolved tab-first, so an instance whose owner is that id may belong
// to the tab — and skipping it by owner id would drop a real
// reference and let the definition be deleted under a live instance.
func TestDeleteSubflow_RefusesWhenTabSharesTheDefinitionID(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"DUP","type":"subflow","name":"Dup","in":[],"out":[],"env":[],"nodes":[],"configs":[]}
		],
		"configs":[]
	}`
	var putGlobal bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// A tab and a subflow definition sharing the id "DUP",
			// with an instance of subflow:DUP in the tab.
			_, _ = w.Write([]byte(`[
				{"id":"DUP","type":"tab","label":"Home"},
				{"id":"i1","type":"subflow:DUP","z":"DUP","x":140,"y":140},
				{"id":"DUP","type":"subflow","name":"Dup"}
			]`))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putGlobal = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "DUP")
	if err == nil {
		t.Fatal("expected the delete to be refused while the tab still instances it, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	ref := inUse.Refs[0]
	if ref.NodeID != "i1" || ref.Owner != "DUP" {
		t.Errorf("unexpected reference: %+v", ref)
	}
	// The runtime resolves the owner tab-first, so the tab is the owner.
	if ref.OwnerKind != SubflowOwnerTab {
		t.Errorf("owner kind = %q, want %q", ref.OwnerKind, SubflowOwnerTab)
	}
	if putGlobal {
		t.Error("the definition was written despite being in use")
	}
}

// TestDeleteSubflow_RefusesWhenInstanceTypeIsAnArray: the runtime
// matches a missing type against /^subflow:(.+)$/ after coercing the
// type with String(), and String(["subflow:x"]) is "subflow:x". An
// array-typed instance is therefore a real reference.
func TestDeleteSubflow_RefusesWhenInstanceTypeIsAnArray(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"i1","type":["subflow:sf_a"],"z":"tab1","x":140,"y":140}
			]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused for an array-typed instance, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].NodeID != "i1" {
		t.Errorf("unexpected reference: %+v", inUse.Refs[0])
	}
}

// TestDeleteSubflow_RefusesWhenNestedInstanceTypeIsAnArray: the same
// coercion applies to an instance nested in another subflow
// definition.
func TestDeleteSubflow_RefusesWhenNestedInstanceTypeIsAnArray(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[],"env":[],"nodes":[],"configs":[]},
			{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"env":[],"nodes":[
				{"id":"n1","type":["subflow:sf_a"],"z":"sf_b","x":140,"y":140}
			],"configs":[]}
		],
		"configs":[]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[{"id":"tab1","type":"tab","label":"Home"}]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused for an array-typed nested instance, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].NodeID != "n1" || inUse.Refs[0].Owner != "sf_b" {
		t.Errorf("unexpected reference: %+v", inUse.Refs[0])
	}
}

// TestDeleteSubflow_FailsClosedOnUnreadableFlowConfiguration: a
// /flows body this client cannot read is not a configuration without
// instances. The delete is refused instead of going through on a
// configuration nobody checked.
func TestDeleteSubflow_FailsClosedOnUnreadableFlowConfiguration(t *testing.T) {
	var putGlobal bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalSubflowsBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// A revisioned envelope with no flows array.
			_, _ = w.Write([]byte(`{"rev":"abc123"}`))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putGlobal = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "sf_a")
	if err == nil {
		t.Fatal("expected the delete to be refused on an unreadable flow configuration, got nil")
	}
	if !strings.Contains(err.Error(), "flow configuration") {
		t.Errorf("error message does not name the unreadable configuration: %s", err.Error())
	}
	if putGlobal {
		t.Error("the definition was written despite the configuration not being readable")
	}
}

// TestJSNumberMatchesJavaScript pins the number rendering against
// JavaScript's own Number::toString.
//
// The runtime coerces a node's type with String() before matching it
// against /^subflow:(.+)$/, and a number can reach that comparison
// inside an array type. Go's own formatting disagrees with JavaScript
// on small magnitudes ("1e-07" against "1e-7") and on negative zero,
// and that difference is enough for the guard to miss a reference.
//
// The expected values are the ones JavaScript produces — the table was
// generated with node, not reasoned about.
func TestJSNumberMatchesJavaScript(t *testing.T) {
	cases := []struct {
		json string
		want string
	}{
		{"0", "0"},
		{"-0", "0"},
		{"0", "0"},
		{"1", "1"},
		{"-1", "-1"},
		{"123", "123"},
		{"123.45", "123.45"},
		{"0.1", "0.1"},
		{"0.2", "0.2"},
		{"0.3", "0.3"},
		{"0.3333333333333333", "0.3333333333333333"},
		{"1e+21", "1e+21"},
		{"1e-7", "1e-7"},
		{"0.000001", "0.000001"},
		{"0.00001", "0.00001"},
		{"1e-16", "1e-16"},
		{"1.5e-7", "1.5e-7"},
		{"123456789012345680000", "123456789012345680000"},
		{"5e-324", "5e-324"},
		{"1.7976931348623157e+308", "1.7976931348623157e+308"},
		{"1e-21", "1e-21"},
		{"0.000001", "0.000001"},
		{"1e-7", "1e-7"},
		{"-1e-7", "-1e-7"},
		{"1.2345678e-9", "1.2345678e-9"},
		{"2.5e-10", "2.5e-10"},
		{"1e+100", "1e+100"},
		{"1e-100", "1e-100"},
		{"999999999999999900000", "999999999999999900000"},
		{"1e-323", "1e-323"},
		{"3.14159265358979", "3.14159265358979"},
		{"10000000000000000", "10000000000000000"},
		{"1000000000000000", "1000000000000000"},
		{"1234567890123456800", "1234567890123456800"},
		{"0.001", "0.001"},
		{"0.5", "0.5"},
		{"2.5", "2.5"},
		{"1e+22", "1e+22"},
		{"1.5e+22", "1.5e+22"},
		{"1e-10", "1e-10"},
		{"6.02e+23", "6.02e+23"},
		{"0.00001", "0.00001"},
		{"100", "100"},
		{"100", "100"},
	}
	for _, c := range cases {
		var f float64
		if err := json.Unmarshal([]byte(c.json), &f); err != nil {
			t.Fatalf("decoding %q: %v", c.json, err)
		}
		if got := jsNumber(f); got != c.want {
			t.Errorf("jsNumber(%s) = %q, want %q", c.json, got, c.want)
		}
	}
}

// TestDeleteSubflow_RefusesWhenInstanceTypeArrayHoldsANumber: a number
// inside an array type changes the coerced text, and the runtime
// resolves the instance against the id that text carries. Go's own
// number formatting disagrees with JavaScript's on small magnitudes
// ("1e-07" against "1e-7"), which is enough to make the guard miss the
// reference — so the rendering has to match JavaScript's exactly.
//
// The id here carries a comma on purpose: an array type joins with
// commas, so a number can only reach the comparison through an id that
// contains one.
func TestDeleteSubflow_RefusesWhenInstanceTypeArrayHoldsANumber(t *testing.T) {
	const globalBody = `{
		"id":"global",
		"subflows":[
			{"id":"X,1e-7","type":"subflow","name":"Comma","in":[],"out":[],"env":[],"nodes":[],"configs":[]}
		],
		"configs":[]
	}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(globalBody))
		case r.Method == "GET" && r.URL.Path == "/flows":
			// String(["subflow:X",1e-7]) is "subflow:X,1e-7" in
			// JavaScript, and that names the definition above.
			_, _ = w.Write([]byte(`[
				{"id":"tab1","type":"tab","label":"Home"},
				{"id":"i1","type":["subflow:X",1e-7],"z":"tab1","x":140,"y":140}
			]`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c := clientWithBackup(t, srv.URL)
	err := c.DeleteSubflow(context.Background(), "X,1e-7")
	if err == nil {
		t.Fatal("expected the delete to be refused for an array-typed instance holding a number, got nil")
	}
	var inUse *SubflowInUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("expected *SubflowInUseError, got %T: %v", err, err)
	}
	if len(inUse.Refs) != 1 {
		t.Fatalf("expected 1 reference, got %d: %+v", len(inUse.Refs), inUse.Refs)
	}
	if inUse.Refs[0].NodeID != "i1" {
		t.Errorf("unexpected reference: %+v", inUse.Refs[0])
	}
}

// updateSubflowRuntime serves a /flow/global envelope and a revisioned
// /flows array, and records what a PUT or a POST carries. Each stays nil
// while the runtime has not been written to.
func updateSubflowRuntime(t *testing.T, envelope, flows string) (*Client, *[]byte, *[]byte) {
	t.Helper()
	var (
		mu       sync.Mutex
		putBody  []byte
		postBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(envelope))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			putBody, _ = io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"id":"sf_a"}`))
		case r.Method == "GET" && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(flows))
		case r.Method == "POST" && r.URL.Path == "/flows":
			postBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return clientWithBackup(t, srv.URL), &putBody, &postBody
}

// fieldOfObject decodes raw and returns the field of the object with the
// given id, wherever it sits in the document. Nil when there is none.
func fieldOfObject(t *testing.T, raw []byte, id, field string) any {
	t.Helper()
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	var found any
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if v["id"] == id {
				if got, ok := v[field]; ok {
					found = got
					return
				}
			}
			for _, x := range v {
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(doc)
	return found
}

// pruneServer models the reads an update with pruning makes and records
// every write, so a test can count deployments and backups through the
// public interface. Successive /flows bodies are served in order; the last
// one repeats.
type pruneServer struct {
	mu       sync.Mutex
	bodies   []string
	gets     int
	puts     [][]byte
	posts    []prunePost
	failPost func([]byte) bool
	backups  string
	client   *Client
}

type prunePost struct {
	body     []byte
	backups  int
	rejected bool
}

func newPruneServer(t *testing.T, envelope string, flows ...string) *pruneServer {
	t.Helper()
	s := &pruneServer{bodies: flows, backups: t.TempDir()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/global":
			_, _ = w.Write([]byte(envelope))
		case r.Method == "PUT" && r.URL.Path == "/flow/global":
			body, _ := io.ReadAll(r.Body)
			s.puts = append(s.puts, body)
			_, _ = w.Write([]byte(`{"id":"sf_a"}`))
		case r.Method == "GET" && r.URL.Path == "/flows":
			body := s.bodies[len(s.bodies)-1]
			if s.gets < len(s.bodies) {
				body = s.bodies[s.gets]
			}
			s.gets++
			_, _ = w.Write([]byte(body))
		case r.Method == "POST" && r.URL.Path == "/flows":
			body, _ := io.ReadAll(r.Body)
			entries, _ := os.ReadDir(s.backups)
			post := prunePost{body: body, backups: len(entries)}
			if s.failPost != nil && s.failPost(body) {
				post.rejected = true
				s.posts = append(s.posts, post)
				http.Error(w, "deployment refused", http.StatusInternalServerError)
				return
			}
			s.posts = append(s.posts, post)
			s.bodies = []string{string(body)} // what was deployed is what is read next
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(Options{BaseURL: srv.URL, Token: "test-token", BackupDir: s.backups})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	s.client = c
	return s
}

func (s *pruneServer) backupCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(s.backups)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// compactJSON re-encodes a decoded value for comparison.
func compactJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The fixtures of issue #451: sf_a has two outputs and an instance wired on
// both, inst_t in a tab and inst_n inside sf_b. A definition with one output
// would orphan the second wire of each.
const (
	sfATwoOutputs   = `{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[{"x":300,"y":100,"wires":[]},{"x":300,"y":140,"wires":[]}]}`
	sfAOneOutput    = `{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[{"x":300,"y":100,"wires":[]}]}`
	sfBWithInstance = `{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"nodes":[
		{"id":"n_b","type":"debug","z":"sf_b","x":100,"y":100,"wires":[]},
		{"id":"inst_n","type":"subflow:sf_a","z":"sf_b","x":200,"y":100,"wires":[["n_b"],["n_b"]]}]}`
	tabWithInstance = `{
		"id":"tab_x","label":"X","nodes":[
			{"id":"n1","type":"debug","z":"tab_x","x":100,"y":100,"wires":[]},
			{"id":"n2","type":"debug","z":"tab_x","x":100,"y":140,"wires":[]},
			{"id":"inst_t","type":"subflow:sf_a","z":"tab_x","x":200,"y":100,"wires":[["n1"],["n2"]]}]}`
	// The runtime lists a nested instance in the flat array as well.
	flatNestedInstance = `{"id":"inst_n","type":"subflow:sf_a","z":"sf_b","x":200,"y":100,"wires":[["n_b"],["n_b"]]}`
	// A second tab with an instance of the same definition, for the
	// multi-tab pruning cases of issue #474.
	tabYWithInstance = `{"id":"tab_y","label":"Y","nodes":[
		{"id":"m1","type":"debug","z":"tab_y","x":100,"y":100,"wires":[]},
		{"id":"inst_u","type":"subflow:sf_a","z":"tab_y","x":200,"y":100,"wires":[["m1"],["m1"]]}]}`
	flatTabY         = `{"id":"tab_y","type":"tab","label":"Y"}`
	flatTabYNode     = `{"id":"m1","type":"debug","z":"tab_y","x":100,"y":100,"wires":[]}`
	flatTabYInstance = `{"id":"inst_u","type":"subflow:sf_a","z":"tab_y","x":200,"y":100,"wires":[["m1"],["m1"]]}`
)

// TestUpdateSubflow_InstanceWiredPastOutputs covers issue #451: dropping an
// output an instance is wired to is refused with the list of instances and
// nothing written; with pruning, the tab instance is trimmed by its own
// deployment and the nested one in the definitions write.
func TestUpdateSubflow_InstanceWiredPastOutputs(t *testing.T) {
	envelope := `{"id":"global","subflows":[` + sfATwoOutputs + `,` + sfBWithInstance + `],"configs":[]}`
	flows := string(testRevisionedTabWith(t, tabWithInstance,
		json.RawMessage(sfATwoOutputs), json.RawMessage(sfBWithInstance), json.RawMessage(flatNestedInstance)))
	c, putBody, postBody := updateSubflowRuntime(t, envelope, flows)

	err := c.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), false)
	if err == nil {
		t.Fatal("expected the update to be refused while instances keep a wire on port 1")
	}
	for _, want := range []string{
		`instance node "inst_t" in tab "tab_x"`,
		`instance node "inst_n" in subflow "sf_b"`,
		"prune_wires",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
	if *putBody != nil || *postBody != nil {
		t.Errorf("a refused update wrote to the runtime: PUT %s POST %s", *putBody, *postBody)
	}

	if err := c.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), true); err != nil {
		t.Fatalf("UpdateSubflow with pruning: %v", err)
	}
	if got := compactJSON(t, fieldOfObject(t, *postBody, "inst_t", "wires")); got != `[["n1"]]` {
		t.Errorf("tab instance wires were not trimmed: %s", got)
	}
	for _, id := range []string{"n1", "n2"} {
		if fieldOfObject(t, *postBody, id, "type") != "debug" {
			t.Errorf("node %s missing from the deployed tab: %s", id, *postBody)
		}
	}
	if got := compactJSON(t, fieldOfObject(t, *putBody, "inst_n", "wires")); got != `[["n_b"]]` {
		t.Errorf("nested instance wires were not trimmed: %s", got)
	}
	if outs, ok := fieldOfObject(t, *putBody, "sf_a", "out").([]any); !ok || len(outs) != 1 {
		t.Errorf("PUT body does not carry the one-output definition: %s", *putBody)
	}
}

// TestUpdateSubflow_PruneRefusesGlobalInstance: an instance filed at global
// scope has no write path, so pruning refuses before deploying any tab.
func TestUpdateSubflow_PruneRefusesGlobalInstance(t *testing.T) {
	globalInstance := `{"id":"inst_g","type":"subflow:sf_a","x":200,"y":100,"wires":[["n1"],["n1"]]}`
	envelope := `{"id":"global","subflows":[` + sfATwoOutputs + `],"configs":[]}`
	flows := string(testRevisionedTabWith(t, tabWithInstance, json.RawMessage(sfATwoOutputs), json.RawMessage(globalInstance)))
	c, putBody, postBody := updateSubflowRuntime(t, envelope, flows)

	err := c.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), true)
	if err == nil || !strings.Contains(err.Error(), `instance node "inst_g"`) || !strings.Contains(err.Error(), "cannot be pruned") {
		t.Fatalf("expected the global instance to be refused, got %v", err)
	}
	if *putBody != nil || *postBody != nil {
		t.Errorf("a refused update wrote to the runtime: PUT %s POST %s", *putBody, *postBody)
	}
}

// TestUpdateSubflow_PruneRefusesUnnameableInstance: an instance whose id is
// not a string cannot be named in a rewrite. Matching it by its empty id
// would trim every node without a readable id, so pruning refuses before
// any write.
func TestUpdateSubflow_PruneRefusesUnnameableInstance(t *testing.T) {
	instance := `{"id":7,"type":"subflow:sf_a","z":"sf_b","x":200,"y":100,"wires":[["n_b"],["n_b"]]}`
	other := `{"id":8,"type":"switch","z":"sf_b","x":250,"y":100,"rules":[{},{}],"wires":[["n_b"],["n_b"]]}`
	sfB := `{"id":"sf_b","type":"subflow","name":"B","in":[],"out":[],"nodes":[
		{"id":"n_b","type":"debug","z":"sf_b","x":100,"y":100,"wires":[]},` + instance + `,` + other + `]}`
	envelope := `{"id":"global","subflows":[` + sfATwoOutputs + `,` + sfB + `],"configs":[]}`
	flows := string(testRevisionedTabWith(t, `{"id":"tab_x","label":"X","nodes":[]}`,
		json.RawMessage(sfATwoOutputs), json.RawMessage(sfB), json.RawMessage(instance), json.RawMessage(other)))
	c, putBody, postBody := updateSubflowRuntime(t, envelope, flows)

	err := c.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), true)
	if err == nil || !strings.Contains(err.Error(), "cannot be pruned") {
		t.Fatalf("expected the unnameable instance to be refused, got %v", err)
	}
	if *putBody != nil || *postBody != nil {
		t.Errorf("a refused prune wrote to the runtime: PUT %s POST %s", *putBody, *postBody)
	}
}

// twoTabPruneConfig is the flat configuration of the two-tab pruning cases:
// tab_x from tabWithInstance and tab_y, one wired instance each.
func twoTabPruneConfig(t *testing.T) string {
	t.Helper()
	return string(testRevisionedTabWith(t, tabWithInstance,
		json.RawMessage(sfATwoOutputs),
		json.RawMessage(flatTabY),
		json.RawMessage(flatTabYNode),
		json.RawMessage(flatTabYInstance)))
}

// TestUpdateSubflow_PruneTwoTabsOneDeployment covers issue #474: pruning
// instances in two tabs is one backup and one deployment, not one per tab.
func TestUpdateSubflow_PruneTwoTabsOneDeployment(t *testing.T) {
	envelope := `{"id":"global","subflows":[` + sfATwoOutputs + `],"configs":[]}`
	s := newPruneServer(t, envelope, twoTabPruneConfig(t))

	if err := s.client.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), true); err != nil {
		t.Fatalf("UpdateSubflow with pruning: %v", err)
	}
	if len(s.posts) != 1 {
		t.Fatalf("two pruned tabs took %d deployments, want 1", len(s.posts))
	}
	// The backup is taken before the deployment, so the count seen by the
	// POST handler is the backup of the pruning deployment alone. The
	// definition write that follows takes its own, as it always did.
	if got := s.posts[0].backups; got != 1 {
		t.Errorf("the pruning deployment ran after %d backups, want 1", got)
	}
	body := s.posts[0].body
	for id, want := range map[string]string{"inst_t": `[["n1"]]`, "inst_u": `[["m1"]]`} {
		if got := compactJSON(t, fieldOfObject(t, body, id, "wires")); got != want {
			t.Errorf("instance %s wires in the deployed body = %s, want %s", id, got, want)
		}
	}
	for _, id := range []string{"n1", "n2", "m1"} {
		if fieldOfObject(t, body, id, "type") != "debug" {
			t.Errorf("node %s missing from the deployed tabs: %s", id, body)
		}
	}
	if len(s.puts) != 1 {
		t.Fatalf("definition writes = %d, want 1", len(s.puts))
	}
	if outs, ok := fieldOfObject(t, s.puts[0], "sf_a", "out").([]any); !ok || len(outs) != 1 {
		t.Errorf("PUT body does not carry the one-output definition: %s", s.puts[0])
	}
	if got := s.backupCount(t); got != 2 {
		t.Errorf("backups = %d, want 2 (the pruned tabs and the definition write)", got)
	}
}

// TestUpdateSubflow_PruneDeploymentFails: a deployment of the combined
// pruned tabs that the runtime refuses surfaces its error, leaves every tab
// untouched and does not write the definition. One tab on its own would have
// been accepted, so a per-tab deployment would have changed the first one.
func TestUpdateSubflow_PruneDeploymentFails(t *testing.T) {
	envelope := `{"id":"global","subflows":[` + sfATwoOutputs + `],"configs":[]}`
	s := newPruneServer(t, envelope, twoTabPruneConfig(t))
	s.failPost = func(body []byte) bool {
		// Refuse only the combined deployment: one tab alone is accepted.
		return strings.Contains(string(body), `"wires":[["n1"]]`) &&
			strings.Contains(string(body), `"wires":[["m1"]]`)
	}

	err := s.client.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), true)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("expected the deployment error to surface, got %v", err)
	}
	if len(s.posts) != 1 || !s.posts[0].rejected {
		t.Errorf("pruned tabs were deployed separately or not at all: %+v", s.posts)
	}
	for _, post := range s.posts {
		if !post.rejected {
			t.Errorf("a tab was deployed although the combined deployment failed: %s", post.body)
		}
	}
	if len(s.puts) != 0 {
		t.Errorf("the definition was written after a failed deployment: %s", s.puts)
	}
}

// TestUpdateSubflow_PruneTabsInSortedOrder covers issue #474: the tabs are
// pruned in sorted id order, so the error does not depend on Go's randomised
// map iteration. The /flows read that finds the instances still holds the
// tabs; the snapshot the prune builds on no longer does, as after a race.
func TestUpdateSubflow_PruneTabsInSortedOrder(t *testing.T) {
	ids := []string{"tab_e", "tab_a", "tab_d", "tab_b", "tab_c"}
	detected := []json.RawMessage{json.RawMessage(sfATwoOutputs)}
	for _, id := range ids {
		detected = append(detected,
			json.RawMessage(`{"id":"`+id+`","type":"tab","label":"`+id+`"}`),
			json.RawMessage(`{"id":"n_`+id+`","type":"debug","z":"`+id+`","x":10,"y":10,"wires":[]}`),
			json.RawMessage(`{"id":"inst_`+id+`","type":"subflow:sf_a","z":"`+id+`","x":50,"y":50,"wires":[["n_`+id+`"],["n_`+id+`"]]}`))
	}
	body, err := json.Marshal(map[string]any{"rev": "r", "flows": detected})
	if err != nil {
		t.Fatal(err)
	}
	stale, err := json.Marshal(map[string]any{"rev": "r", "flows": []json.RawMessage{json.RawMessage(sfATwoOutputs)}})
	if err != nil {
		t.Fatal(err)
	}
	envelope := `{"id":"global","subflows":[` + sfATwoOutputs + `],"configs":[]}`
	s := newPruneServer(t, envelope, string(body), string(stale))

	err = s.client.UpdateSubflow(context.Background(), "sf_a", json.RawMessage(sfAOneOutput), true)
	if err == nil || !strings.Contains(err.Error(), "/flow/tab_a") {
		t.Fatalf("expected the first tab in sorted order to be reported, got %v", err)
	}
	for _, id := range ids {
		if id == "tab_a" {
			continue
		}
		if strings.Contains(err.Error(), "/flow/"+id) {
			t.Errorf("the reported tab is not the first in sorted order: %v", err)
		}
	}
	if len(s.posts) != 0 || len(s.puts) != 0 {
		t.Errorf("a prune that could not build every tab wrote to the runtime: POST %d PUT %d", len(s.posts), len(s.puts))
	}
}

// TestInstantiateSubflow_PortsBeyondOutputs covers issue #451: an instance
// wired past the definition's outputs is refused before anything is written;
// one wired up to the last output is added.
func TestInstantiateSubflow_PortsBeyondOutputs(t *testing.T) {
	def := json.RawMessage(`{"id":"sf_a","type":"subflow","name":"A","in":[],"out":[{"x":300,"y":100,"wires":[]},{"x":300,"y":140,"wires":[]}]}`)
	tab := `{"id":"tab_x","label":"X","nodes":[{"id":"n1","type":"debug","z":"tab_x","x":140,"y":140,"wires":[]}]}`
	for _, tc := range []struct{ name, wires, wantErr string }{
		{"three ports on two outputs", `[["n1"],["n1"],["n1"]]`, `subflow "sf_a" has 2 output(s), but the instance wires 3 port(s)`},
		{"one port per output", `[["n1"],[]]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posted bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/flow/global":
					_, _ = w.Write([]byte(`{"id":"global","subflows":[` + string(def) + `],"configs":[]}`))
				case r.Method == "GET" && r.URL.Path == "/flows":
					_, _ = w.Write(testRevisionedTabWith(t, tab, def))
				case r.Method == "POST" && r.URL.Path == "/flows":
					posted = true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
			}))
			t.Cleanup(srv.Close)

			params := json.RawMessage(`{"id":"inst_1","x":300,"y":300,"wires":` + tc.wires + `}`)
			_, err := clientWithBackup(t, srv.URL).InstantiateSubflow(context.Background(), "tab_x", "sf_a", params)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("InstantiateSubflow: %v", err)
				}
				if !posted {
					t.Error("the instance wired up to the last output was not deployed")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected %q, got %v", tc.wantErr, err)
			}
			if posted {
				t.Error("an instance with more ports than outputs was deployed")
			}
		})
	}
}
