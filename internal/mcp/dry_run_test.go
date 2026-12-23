package mcp

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

const dryRunConfig = `[
	{"id":"t1","type":"tab","label":"One"},
	{"id":"t2","type":"tab","label":"Two"},
	{"id":"a","type":"inject","z":"t1","name":"old","x":1,"y":1,"wires":[["b"]]},
	{"id":"b","type":"debug","z":"t1","x":2,"y":1,"wires":[]},
	{"id":"c","type":"debug","z":"t2","x":1,"y":1,"wires":[]},
	{"id":"broker","type":"mqtt-broker","name":"global"}
]`

// dryRunUpdate renames a, moves nothing, drops b and adds d.
const dryRunUpdate = `{"id":"t1","label":"One","nodes":[
	{"id":"a","type":"inject","z":"t1","name":"new","x":1,"y":1,"wires":[["d"]]},
	{"id":"d","type":"debug","z":"t1","x":3,"y":1,"wires":[]}
]}`

// dryRunRuntime keeps a flow configuration and applies the writes to it.
type dryRunRuntime struct {
	mu     sync.Mutex
	flows  []json.RawMessage
	writes []string
}

func (f *dryRunRuntime) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet {
		f.writes = append(f.writes, r.Method+" "+r.URL.Path)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/nodes":
		_, _ = w.Write([]byte(`[{"types":["inject","debug","function","mqtt-broker","exec"],"enabled":true}]`))
	case r.Method == http.MethodGet && r.URL.Path == "/flows":
		var out any = f.flows
		if r.Header.Get("Node-RED-API-Version") == "v2" {
			out = map[string]any{"rev": "1", "flows": f.flows}
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && r.URL.Path == "/flows":
		var body json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		var envelope struct {
			Flows []json.RawMessage `json:"flows"`
		}
		if json.Unmarshal(body, &f.flows) != nil && json.Unmarshal(body, &envelope) == nil {
			f.flows = envelope.Flows
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/flow/"):
		id, before := strings.TrimPrefix(r.URL.Path, "/flow/"), len(f.flows)
		f.flows = slices.DeleteFunc(f.flows, func(raw json.RawMessage) bool {
			var n struct{ ID, Z string }
			_ = json.Unmarshal(raw, &n)
			return n.ID == id || n.Z == id
		})
		if len(f.flows) == before {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/flow/global":
		f.serveGlobal(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// serveGlobal mirrors getFlow("global") and updateFlow("global") of
// @node-red/runtime/lib/flows/index.js.
func (f *dryRunRuntime) serveGlobal(w http.ResponseWriter, r *http.Request) {
	type object = map[string]any
	var tabs, global, subflows []object
	owned := map[any][]object{}
	isTab := map[any]bool{}
	for _, raw := range f.flows {
		var n object
		_ = json.Unmarshal(raw, &n)
		switch {
		case n["type"] == "tab":
			isTab[n["id"]] = true
			tabs = append(tabs, n)
		case n["type"] == "subflow":
			subflows = append(subflows, n)
		case n["z"] == nil:
			n["_users"] = []string{}
			global = append(global, n)
		default:
			owned[n["z"]] = append(owned[n["z"]], n)
		}
	}
	if r.Method == http.MethodGet {
		for _, sf := range subflows {
			sf["nodes"] = owned[sf["id"]]
		}
		_ = json.NewEncoder(w).Encode(object{"id": "global", "subflows": subflows, "configs": global})
		return
	}
	next := tabs
	for id := range isTab {
		next = append(next, owned[id]...)
	}
	var body struct{ Subflows, Configs []object }
	_ = json.NewDecoder(r.Body).Decode(&body)
	next = append(next, body.Configs...)
	for _, sf := range body.Subflows {
		members, _ := sf["nodes"].([]any)
		for _, member := range members {
			next = append(next, member.(object))
		}
		delete(sf, "nodes")
		next = append(next, sf)
	}
	f.flows = nil
	for _, n := range next {
		raw, _ := json.Marshal(n)
		f.flows = append(f.flows, raw)
	}
	w.WriteHeader(http.StatusNoContent)
}

func dryRunServer(t *testing.T) (*Server, *dryRunRuntime, string) {
	t.Helper()
	return dryRunServerWith(t, dryRunConfig)
}

func dryRunServerWith(t *testing.T, config string) (*Server, *dryRunRuntime, string) {
	t.Helper()
	runtime := &dryRunRuntime{}
	if err := json.Unmarshal([]byte(config), &runtime.flows); err != nil {
		t.Fatal(err)
	}
	s, dir := serverWithMockAndBackups(t, runtime.ServeHTTP)
	return s, runtime, dir
}

// callRegistered calls a tool through its registration, which is where the
// dry_run policy lives, and returns the text and whether it is an error.
func callRegistered(t *testing.T, s *Server, tool string, args map[string]any) (string, bool) {
	t.Helper()
	var response struct {
		Result *struct {
			IsError bool              `json:"isError"`
			Content []mcp.TextContent `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	raw := registeredToolCall(t, s, tool, args)
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("%s: %v in %s", tool, err, raw)
	}
	if response.Error != nil {
		return response.Error.Message, true
	}
	return response.Result.Content[0].Text, response.Result.IsError
}

func jsonBlock(t *testing.T, text string) string {
	t.Helper()
	_, block, found := strings.Cut(text, "```json\n")
	block, _, closed := strings.Cut(block, "\n```")
	if !found || !closed {
		t.Fatalf("no JSON block in %q", text)
	}
	return block
}

func assertUntouched(t *testing.T, runtime *dryRunRuntime, dir string, wantFiles int) {
	t.Helper()
	if len(runtime.writes) != 0 {
		t.Errorf("a dry run sent %v", runtime.writes)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != wantFiles {
		t.Errorf("%d files in the backup directory, want %d", len(files), wantFiles)
	}
}

// Issue #524: a dry run only reads, and it announces what diff_flows reports
// after the same write.
func TestDryRunMatchesTheWrite(t *testing.T) {
	for _, tt := range []struct {
		tool string
		args map[string]any
		want []string // ids in the difference
	}{
		{"update_flow", map[string]any{"id": "t1", "flow": dryRunUpdate}, []string{"a", "b", "d"}},
		{"delete_flow", map[string]any{"id": "t1"}, []string{"t1", "a", "b"}},
		{"set_flows", map[string]any{"flows": `[{"id":"t1","type":"tab","label":"Renamed"},{"id":"n","type":"debug","z":"t1","x":1,"y":1,"wires":[]}]`},
			[]string{"t1", "n", "t2", "a", "b", "c", "broker"}},
		{"restore_backup", map[string]any{"backup": "saved.json"}, []string{"t1", "t2", "z", "a", "b", "c", "broker"}},
	} {
		t.Run(tt.tool, func(t *testing.T) {
			s, runtime, dir := dryRunServer(t)
			writeTestBackup(t, dir, "saved.json", `[{"id":"z","type":"tab","label":"Saved"}]`)

			assertDryRunMatches(t, s, runtime, dir, dryRunConfig, tt.tool, tt.args, tt.want, 1)
		})
	}
}

// assertDryRunMatches makes a dry run and then the write, and compares what the
// first announced with what diff_flows reports. want holds the ids of the
// objects in the difference, and writes the requests the real write sends.
func assertDryRunMatches(t *testing.T, s *Server, runtime *dryRunRuntime, dir, config, tool string, args map[string]any, want []string, writes int) string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	args["dry_run"] = true
	preview, isError := callRegistered(t, s, tool, args)
	if isError || !strings.HasPrefix(preview, "Dry run: nothing was deployed") {
		t.Fatalf("dry run = %q", preview)
	}
	assertUntouched(t, runtime, dir, len(files))
	block := jsonBlock(t, preview)
	var diff nodered.FlowsDiff
	if err := json.Unmarshal([]byte(block), &diff); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, change := range slices.Concat(diff.Added, diff.Removed, diff.Changed) {
		got = append(got, change.ID)
	}
	slices.Sort(got)
	if want := slices.Sorted(slices.Values(want)); !slices.Equal(got, want) {
		t.Errorf("the difference has %v, want %v: %s", got, want, block)
	}

	writeTestBackup(t, dir, "before.json", config)
	args["dry_run"] = false
	if text, isError := callRegistered(t, s, tool, args); isError {
		t.Fatalf("write = %q", text)
	}
	if len(runtime.writes) != writes {
		t.Fatalf("writes = %v, want %d", runtime.writes, writes)
	}
	after, _ := callRegistered(t, s, "diff_flows", map[string]any{"from": "before.json"})
	if got := jsonBlock(t, after); got != block {
		t.Errorf("the write made\n%s\nand the dry run announced\n%s", got, block)
	}
	return preview
}

// dryRunSubflows uses sf, with two outputs, in both tabs and inside outer.
const dryRunSubflows = `[
	{"id":"t1","type":"tab","label":"One"},
	{"id":"t2","type":"tab","label":"Two"},
	{"id":"sf","type":"subflow","name":"Split","in":[],"out":[{"wires":[{"id":"m","port":0}]},{"wires":[{"id":"m","port":0}]}]},
	{"id":"m","type":"function","z":"sf","func":"return msg;","x":1,"y":1,"wires":[[]]},
	{"id":"outer","type":"subflow","name":"Outer","in":[],"out":[]},
	{"id":"nested","type":"subflow:sf","z":"outer","x":1,"y":1,"wires":[[],["od"]]},
	{"id":"od","type":"debug","z":"outer","x":2,"y":1,"wires":[]},
	{"id":"unused","type":"subflow","name":"Unused","in":[],"out":[]},
	{"id":"um","type":"debug","z":"unused","x":1,"y":1,"wires":[]},
	{"id":"i1","type":"subflow:sf","z":"t1","x":1,"y":1,"wires":[["d1"],["d1"]]},
	{"id":"d1","type":"debug","z":"t1","x":2,"y":1,"wires":[]},
	{"id":"i2","type":"subflow:sf","z":"t2","x":1,"y":1,"wires":[[],["d2"]]},
	{"id":"d2","type":"debug","z":"t2","x":2,"y":1,"wires":[]},
	{"id":"broker","type":"mqtt-broker","name":"global"}
]`

const oneOutput = `{"id":"sf","type":"subflow","name":"Split","in":[],"out":[{"wires":[{"id":"m","port":0}]}],
	"nodes":[{"id":"m","type":"function","z":"sf","func":"return msg;","x":1,"y":1,"wires":[[]]}]}`

// Issue #532: the same promise for the tools that change one node, one tab or
// one subflow.
func TestDryRunOfGranularToolsMatchesTheWrite(t *testing.T) {
	for _, tt := range []struct {
		name, tool string
		args       map[string]any
		want       []string
		writes     int
	}{
		{"add_node", "add_node", map[string]any{"flow_id": "t1", "node": map[string]any{"id": "n", "type": "debug", "x": 1, "y": 2, "wires": []any{}}}, []string{"n"}, 1},
		{"update_node", "update_node", map[string]any{"flow_id": "t1", "node_id": "d1", "properties": `{"name":"renamed"}`}, []string{"d1"}, 1},
		{"delete_node", "delete_node", map[string]any{"flow_id": "t1", "node_id": "d1"}, []string{"d1", "i1"}, 1},
		{"connect_nodes", "connect_nodes", map[string]any{"flow_id": "t2", "from_id": "i2", "port": 0, "to_id": "d2"}, []string{"i2"}, 1},
		{"disable_flow", "disable_flow", map[string]any{"id": "t1"}, []string{"t1"}, 1},
		{"enable_flow", "enable_flow", map[string]any{"id": "t1"}, []string{"t1"}, 1},
		{"create_subflow", "create_subflow", map[string]any{"subflow": `{"id":"new","type":"subflow","name":"New","in":[],"out":[],"nodes":[{"id":"nm","type":"debug","z":"new","x":1,"y":1,"wires":[]}]}`}, []string{"new", "nm"}, 1},
		{"update_subflow", "update_subflow", map[string]any{"id": "unused", "subflow": `{"id":"unused","type":"subflow","name":"Used","in":[],"out":[],"nodes":[]}`}, []string{"unused", "um"}, 1},
		// The tabs and the definitions are two writes and one difference.
		{"update_subflow with prune_wires", "update_subflow", map[string]any{"id": "sf", "subflow": oneOutput, "prune_wires": true}, []string{"sf", "i1", "i2", "nested"}, 2},
		{"delete_subflow", "delete_subflow", map[string]any{"id": "unused"}, []string{"unused", "um"}, 1},
		{"instantiate_subflow", "instantiate_subflow", map[string]any{"flow_id": "t1", "subflow_id": "sf", "params": map[string]any{"id": "i3"}}, []string{"i3"}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, runtime, dir := dryRunServerWith(t, dryRunSubflows)
			assertDryRunMatches(t, s, runtime, dir, dryRunSubflows, tt.tool, tt.args, tt.want, tt.writes)
		})
	}
}

func TestDryRunOfGranularToolsReturnsTheErrorOfTheWrite(t *testing.T) {
	for _, tt := range []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"add: duplicate id", "add_node", map[string]any{"flow_id": "t1", "node": map[string]any{"id": "d2", "type": "debug", "x": 1, "y": 2, "wires": []any{}}}, "already exists"},
		{"add: denied type", "add_node", map[string]any{"flow_id": "t1", "node": map[string]any{"id": "n", "type": "exec", "x": 1, "y": 2, "wires": []any{}}}, "exec"},
		{"update: no such node", "update_node", map[string]any{"flow_id": "t1", "node_id": "gone", "properties": `{"name":"x"}`}, "gone"},
		{"delete: no such tab", "delete_node", map[string]any{"flow_id": "gone", "node_id": "d1"}, "404"},
		{"connect: port past the outputs", "connect_nodes", map[string]any{"flow_id": "t1", "from_id": "i1", "port": 5, "to_id": "d1"}, "output"},
		{"disable: no such tab", "disable_flow", map[string]any{"id": "gone"}, "404"},
		{"create: id in use", "create_subflow", map[string]any{"subflow": oneOutput}, "already exists"},
		{"update: wires on a lost port", "update_subflow", map[string]any{"id": "sf", "subflow": oneOutput}, "prune_wires"},
		{"delete: in use", "delete_subflow", map[string]any{"id": "sf"}, "i1"},
		{"instantiate: no such subflow", "instantiate_subflow", map[string]any{"flow_id": "t1", "subflow_id": "gone"}, "gone"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, runtime, dir := dryRunServerWith(t, dryRunSubflows)
			s.nrClient.SetNodePolicy(func(nodeType string) bool { return nodeType != "exec" })
			write, isError := callRegistered(t, s, tt.tool, tt.args)
			if !isError || !strings.Contains(write, tt.want) {
				t.Fatalf("the write should be refused naming %q, got %q", tt.want, write)
			}
			tt.args["dry_run"] = true
			if preview, isError := callRegistered(t, s, tt.tool, tt.args); !isError || preview != write {
				t.Errorf("dry run = %q\nwrite = %q", preview, write)
			}
			assertUntouched(t, runtime, dir, 0)
		})
	}
}

func TestDryRunOfAGeneratedInstanceID(t *testing.T) {
	s, runtime, dir := dryRunServerWith(t, dryRunSubflows)
	args := map[string]any{"flow_id": "t1", "subflow_id": "sf", "dry_run": true}
	text, isError := callRegistered(t, s, "instantiate_subflow", args)
	if isError || !strings.Contains(text, "the real write will use a different one") {
		t.Errorf("dry run = %q, want it to say that the id is not final", text)
	}
	args["params"] = map[string]any{"id": "mine"}
	if text, _ := callRegistered(t, s, "instantiate_subflow", args); strings.Contains(text, "different one") {
		t.Errorf("dry run with an id = %q", text)
	}
	assertUntouched(t, runtime, dir, 0)
}

func TestDryRunOfAnExistingWire(t *testing.T) {
	s, runtime, dir := dryRunServerWith(t, dryRunSubflows)
	text, isError := callRegistered(t, s, "connect_nodes", map[string]any{"flow_id": "t1", "from_id": "i1", "port": 0, "to_id": "d1", "dry_run": true})
	if isError || !strings.Contains(text, "already wired") {
		t.Errorf("dry run = %q", text)
	}
	assertUntouched(t, runtime, dir, 0)
}

func TestDryRunWithoutChanges(t *testing.T) {
	s, runtime, dir := dryRunServer(t)
	text, isError := callRegistered(t, s, "set_flows", map[string]any{"flows": dryRunConfig, "dry_run": true})
	if isError || !strings.Contains(text, "would not change the live configuration") {
		t.Errorf("dry run = %q", text)
	}
	assertUntouched(t, runtime, dir, 0)
}

func TestDryRunReturnsTheErrorOfTheWrite(t *testing.T) {
	const dangling = `[{"id":"t1","type":"tab"},{"id":"a","type":"inject","z":"t1","x":1,"y":1,"wires":[["gone"]]}]`
	for _, tt := range []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"update: wire to nowhere", "update_flow", map[string]any{"id": "t1", "flow": strings.Replace(dryRunUpdate, `["d"]`, `["gone"]`, 1)}, "gone"},
		{"update: unknown tab", "update_flow", map[string]any{"id": "nope", "flow": `{"label":"x","nodes":[]}`}, "404"},
		{"update: unknown type", "update_flow", map[string]any{"id": "t1", "flow": strings.Replace(dryRunUpdate, `"debug"`, `"missing-type"`, 1)}, "missing-type"},
		{"update: denied type", "update_flow", map[string]any{"id": "t1", "flow": strings.Replace(dryRunUpdate, `"debug"`, `"exec"`, 1)}, "exec"},
		{"set: wire to nowhere", "set_flows", map[string]any{"flows": dangling}, "gone"},
		{"set: no tab", "set_flows", map[string]any{"flows": `[{"id":"a","type":"debug"}]`}, "tab"},
		{"restore: wire to nowhere", "restore_backup", map[string]any{"backup": "dangling.json"}, "gone"},
		{"restore: denied type", "restore_backup", map[string]any{"backup": "denied.json", "force": true}, "exec"},
		{"restore: no such backup", "restore_backup", map[string]any{"backup": "none.json"}, "none.json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, runtime, dir := dryRunServer(t)
			s.nrClient.SetNodePolicy(func(nodeType string) bool { return nodeType != "exec" })
			writeTestBackup(t, dir, "dangling.json", dangling)
			writeTestBackup(t, dir, "denied.json", strings.Replace(dangling, `"inject"`, `"exec"`, 1))
			write, isError := callRegistered(t, s, tt.tool, tt.args)
			if !isError || !strings.Contains(write, tt.want) {
				t.Fatalf("the write should be refused naming %q, got %q", tt.want, write)
			}
			tt.args["dry_run"] = true
			if preview, isError := callRegistered(t, s, tt.tool, tt.args); !isError || preview != write {
				t.Errorf("dry run = %q\nwrite = %q", preview, write)
			}
			assertUntouched(t, runtime, dir, 2)
		})
	}

	// The runtime refuses this one, so only the reason can be the same.
	t.Run("delete: unknown tab", func(t *testing.T) {
		s, runtime, dir := dryRunServer(t)
		for _, id := range []string{"nope", "a"} {
			text, isError := callRegistered(t, s, "delete_flow", map[string]any{"id": id, "dry_run": true})
			if !isError || !strings.Contains(text, "DELETE /flow/"+id+": HTTP 404") {
				t.Errorf("dry run of deleting %q = %q", id, text)
			}
		}
		assertUntouched(t, runtime, dir, 0)
	})
}

func TestDryRunHonorsForce(t *testing.T) {
	s, runtime, dir := dryRunServer(t)
	const dangling = `[{"id":"t1","type":"tab"},{"id":"a","type":"inject","z":"t1","x":1,"y":1,"wires":[["gone"]]}]`
	writeTestBackup(t, dir, "dangling.json", dangling)
	for tool, args := range map[string]map[string]any{
		"set_flows":      {"flows": dangling},
		"restore_backup": {"backup": "dangling.json"},
	} {
		args["force"], args["dry_run"] = true, true
		if text, isError := callRegistered(t, s, tool, args); isError || !strings.Contains(text, "NOT validated") {
			t.Errorf("%s = %q", tool, text)
		}
	}
	assertUntouched(t, runtime, dir, 1)
}

func TestDryRunHidesCredentials(t *testing.T) {
	s, _, _ := dryRunServer(t)
	flows := strings.Replace(dryRunConfig, `"name":"global"`, `"name":"global","credentials":{"user":"u-secret","password":"p-secret"}`, 1)
	text, isError := callRegistered(t, s, "set_flows", map[string]any{"flows": flows, "dry_run": true})
	if isError || strings.Contains(text, "secret") {
		t.Errorf("the answer shows a credential: %q", text)
	}
	if !strings.Contains(text, `"hidden": true`) {
		t.Errorf("the answer should say that credentials are sent: %q", text)
	}
}

// Ignoring a dry_run would change the runtime of someone who asked for the
// opposite, so no write tool may do it.
func TestDryRunIsNeverIgnored(t *testing.T) {
	s, runtime, dir := dryRunServer(t)
	for _, tt := range []struct {
		tool  string
		value any
		want  string
	}{
		{"create_flow", true, "create_flow has no dry_run argument"},
		{"import_flow", true, "import_flow has no dry_run argument"},
		{"set_flows_state", "true", "set_flows_state has no dry_run argument"},
		{"set_context", true, "set_context has no dry_run argument"},
		{"inject_node", true, "inject_node has no dry_run argument"},
		{"delete_flow", "yes", "cannot be converted to bool"},
		{"delete_flow", []any{true}, "is not a bool"},
	} {
		args := map[string]any{"dry_run": tt.value, "id": "t1", "flow_id": "t1", "node_id": "b", "state": "stop", "scope": "global", "key": "k", "value": "1"}
		text, isError := callRegistered(t, s, tt.tool, args)
		if !isError || !strings.Contains(text, tt.want) || !strings.Contains(text, "nothing was changed") {
			t.Errorf("%s with dry_run=%v = %q", tt.tool, tt.value, text)
		}
	}
	assertUntouched(t, runtime, dir, 0)
}

func TestDryRunFailureIsNotIndeterminate(t *testing.T) {
	var requests atomic.Int32
	s, _ := serverWithMock(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	})
	text, isError := callRegistered(t, s, "delete_flow", map[string]any{"id": "t1", "dry_run": true})
	if !isError || strings.Contains(text, "indeterminate") {
		t.Errorf("dry run = %q, want a plain failure", text)
	}
	if got := requests.Load(); got < maxRetries+1 {
		t.Errorf("%d requests, want a dry run to be retried like a read", got)
	}
}
