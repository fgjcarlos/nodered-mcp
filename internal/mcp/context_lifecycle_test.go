package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// contextRuntime models the revisioned Node-RED API, not MCP's internal state.
type contextRuntime struct {
	mu          sync.Mutex
	flows       []json.RawMessage
	deployed    [][]json.RawMessage
	injects     int
	injected    map[string]json.RawMessage
	loseInstall bool
	conflict    bool
	inject404   bool
	ackError    bool
	editOnAck   bool
}

func (rt *contextRuntime) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if serveTestPalette(w, r) {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/settings":
		_, _ = w.Write([]byte(`{"version":"5.0.9"}`))
	case r.Method == "GET" && r.URL.Path == "/flows":
		entries := append([]json.RawMessage{}, rt.flows...)
		if r.Header.Get("Node-RED-API-Version") != "v2" {
			_ = json.NewEncoder(w).Encode(entries)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"rev": fmt.Sprint(len(rt.deployed)), "flows": entries})
	case r.Method == "POST" && r.URL.Path == "/flows":
		var body struct {
			Rev   string            `json:"rev"`
			Flows []json.RawMessage `json:"flows"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Header.Get("Node-RED-API-Version") != "v2" || r.Header.Get("Node-RED-Deployment-Type") != "nodes" {
			http.Error(w, "expected a revisioned nodes-only deployment", http.StatusBadRequest)
			return
		}
		if body.Rev != fmt.Sprint(len(rt.deployed)) || rt.conflict {
			http.Error(w, `{"code":"version_mismatch"}`, http.StatusConflict)
			return
		}
		rt.flows = body.Flows
		rt.deployed = append(rt.deployed, body.Flows)
		if rt.loseInstall && len(rt.deployed) == 1 {
			http.Error(w, "lost installation response", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"rev": fmt.Sprint(len(rt.deployed))})
	case r.Method == "POST" && r.URL.Path == "/flows/state":
		_, _ = w.Write([]byte(`{"state":"stop"}`))
	case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/inject/"):
		rt.injects++
		if rt.inject404 && rt.injects == 1 {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&rt.injected); err != nil {
			http.Error(w, "invalid inject body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/context/node/"):
		if rt.editOnAck {
			rt.flows = append(append([]json.RawMessage{}, rt.flows...), json.RawMessage(`{"id":"external","type":"tab"}`))
			rt.editOnAck = false
		}
		if rt.injected == nil {
			_, _ = w.Write([]byte(`{"format":"undefined","msg":"(undefined)"}`))
		} else if rt.ackError {
			_, _ = w.Write([]byte(`{"format":"boolean","msg":"false"}`))
		} else {
			_, _ = w.Write([]byte(`{"format":"boolean","msg":"true"}`))
		}
	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func TestSetContext_TemporaryNodesAndTab(t *testing.T) {
	for _, scope := range []string{"global", "flow"} {
		t.Run(scope, func(t *testing.T) {
			tab := json.RawMessage(`{"id":"target","type":"tab","label":"User tab"}`)
			node := json.RawMessage(`{"id":"existing","z":"target","type":"function","wires":[],"func":"return msg;"}`)
			original := []json.RawMessage{tab, node}
			rt := &contextRuntime{flows: original}
			h := httptest.NewServer(rt)
			defer h.Close()
			s := newTestContextServerAt(t, h.URL, t.TempDir())
			args := map[string]any{"scope": scope, "key": "answer", "value": "42"}
			if scope == "flow" {
				args["id"] = "target"
			}
			res, err := callHelperTool(context.Background(), s, "set_context", args)
			if err != nil || res.IsError {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			rt.mu.Lock()
			defer rt.mu.Unlock()
			if len(rt.deployed) != 2 || rt.injects != 1 || !reflect.DeepEqual(rt.flows, original) {
				t.Fatalf("configuration not restored: deploys=%d injects=%d flows=%s", len(rt.deployed), rt.injects, rt.flows)
			}
			wantAdded := 2
			if scope == "global" {
				wantAdded++
			}
			if len(rt.deployed[0]) != len(original)+wantAdded || !reflect.DeepEqual(rt.deployed[0][:len(original)], original) {
				t.Fatalf("existing entries changed or wrong scope: %s", rt.deployed[0])
			}
			for _, raw := range rt.deployed[0][len(original):] {
				var entry struct{ Z string }
				_ = json.Unmarshal(raw, &entry)
				if scope == "flow" && entry.Z != "target" {
					t.Fatalf("helper not in requested tab: %s", raw)
				}
			}
			backups, err := s.nrClient.ListBackups()
			if err != nil || len(backups) != 1 {
				t.Fatalf("expected one backup, taken before the helper; backups=%+v err=%v", backups, err)
			}
			saved, err := s.nrClient.ReadBackup(backups[0].Name)
			if err != nil || !reflect.DeepEqual(nodered.FlowArray(saved), original) {
				t.Fatalf("the backup is not the configuration before the write: %s err=%v", saved, err)
			}
			if string(rt.injected["value"]) != "42" || string(rt.injected["key"]) != `"answer"` || string(rt.injected["scope"]) != fmt.Sprintf("%q", scope) || string(rt.injected["__user_inject_props__"]) != "[]" {
				t.Errorf("wrong inject payload: %s", rt.injected)
			}
		})
	}
}

// Issue #505: set_context leaves the configuration as it was, so however often
// it runs it must not evict the snapshots that protect real edits.
func TestSetContext_KeepsTheSnapshotsOfEdits(t *testing.T) {
	const keep = 4
	names := func(c *nodered.Client) (out []string) {
		backups, err := c.ListBackups()
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range backups {
			out = append(out, b.Name)
		}
		return out
	}
	rt := &contextRuntime{}
	h := httptest.NewServer(rt)
	defer h.Close()
	c, err := nodered.NewClient(nodered.Options{BaseURL: h.URL, BackupDir: t.TempDir(), BackupKeep: keep})
	if err != nil {
		t.Fatal(err)
	}
	s := New(c, Options{Version: "test"})
	edit := func(i int) {
		t.Helper()
		rt.mu.Lock()
		rt.flows = []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"id":"tab","type":"tab","label":"edit %d"}`, i))}
		rt.mu.Unlock()
		// Stands for any write that takes the ordinary snapshot first.
		if err := c.SetFlowsState(context.Background(), "stop"); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 8 {
		edit(i)
	}
	before := names(c)
	if len(before) != keep+1 { // the window and the session's first
		t.Fatalf("backups = %d, want %d", len(before), keep+1)
	}
	rt.mu.Lock()
	rt.flows = []json.RawMessage{json.RawMessage(`{"id":"tab","type":"tab","label":"last edit"}`)}
	rt.mu.Unlock()
	for range 10 {
		res, err := callHelperTool(context.Background(), s, "set_context", map[string]any{"scope": "global", "key": "k", "value": "1"})
		if err != nil || res.IsError {
			t.Fatalf("result=%+v err=%v", res, err)
		}
	}
	after := names(c)
	if len(after) != keep+2 || !reflect.DeepEqual(after[1:], before) {
		t.Fatalf("ten set_context calls changed the snapshots of the edits:\nbefore %v\nafter  %v", before, after)
	}
	// The next edit starts from the configuration set_context already saved.
	if err := c.SetFlowsState(context.Background(), "stop"); err != nil {
		t.Fatal(err)
	}
	if final := names(c); len(final) != keep+1 || final[0] != after[0] {
		t.Errorf("the window did not return to its size: %v", final)
	}
}

func TestSetContext_UsesOnlySafeRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		runtime                     *contextRuntime
		message                     string
		deploys, injects, remaining int
	}{
		{name: "lost installation response", runtime: &contextRuntime{loseInstall: true}, message: "context write not dispatched", deploys: 2},
		{name: "version conflict", runtime: &contextRuntime{conflict: true}, message: "version_mismatch"},
		{name: "confirmed store error", runtime: &contextRuntime{ackError: true}, message: "Node-RED rejected the context write", deploys: 2, injects: 1},
		{name: "temporary route 404", runtime: &contextRuntime{inject404: true}, deploys: 2, injects: 2},
		{name: "external edit", runtime: &contextRuntime{editOnAck: true}, message: "cleanup failed", deploys: 1, injects: 1, remaining: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := tc.runtime
			h := httptest.NewServer(rt)
			defer h.Close()
			s := newTestContextServerAt(t, h.URL, t.TempDir())
			res, err := callHelperTool(context.Background(), s, "set_context", map[string]any{"scope": "global", "key": "answer", "value": "42"})
			if err != nil || res.IsError != (tc.message != "") || !strings.Contains(resultFirstText(res), tc.message) {
				t.Fatalf("result=%+v err=%v, want %q", res, err, tc.message)
			}
			rt.mu.Lock()
			defer rt.mu.Unlock()
			if len(rt.deployed) != tc.deploys || rt.injects != tc.injects || len(rt.flows) != tc.remaining {
				t.Fatalf("deploys=%d injects=%d remaining=%s", len(rt.deployed), rt.injects, rt.flows)
			}
			if tc.remaining != 0 && (string(rt.flows[len(rt.flows)-1]) != `{"id":"external","type":"tab"}` || !strings.Contains(resultFirstText(res), "mcp_ctx_tab_")) {
				t.Fatal("cleanup must preserve the external edit and report the remaining helper")
			}
		})
	}
}

func TestSetContext_RefusesUnsupportedTargets(t *testing.T) {
	rt := &contextRuntime{flows: []json.RawMessage{json.RawMessage(`{"id":"disabled","type":"tab","disabled":true}`)}}
	h := httptest.NewServer(rt)
	defer h.Close()
	s := newTestContextServerAt(t, h.URL, t.TempDir())
	for _, tc := range []struct{ scope, id, message string }{
		{"node", "n1", "private context are not supported"},
		{"flow", "missing", "flow tab not found"},
		{"flow", "disabled", "is disabled"},
	} {
		res, err := callHelperTool(context.Background(), s, "set_context", map[string]any{"scope": tc.scope, "id": tc.id, "key": "answer", "value": "42"})
		if err != nil || !res.IsError || !strings.Contains(resultFirstText(res), tc.message) {
			t.Errorf("%s %s result=%+v err=%v", tc.scope, tc.id, res, err)
		}
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.deployed) != 0 || rt.injects != 0 || len(rt.flows) != 1 {
		t.Fatalf("rejected calls changed the runtime: %+v", rt.flows)
	}
	backups, err := s.nrClient.ListBackups()
	if err != nil || len(backups) != 0 {
		t.Fatalf("rejected calls took a backup: backups=%+v err=%v", backups, err)
	}
}

func callHelperTool(ctx context.Context, s *Server, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	request, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	raw, err := json.Marshal(s.mcpServer.HandleMessage(ctx, request))
	if err != nil {
		return nil, err
	}
	var response struct {
		Error  any                `json:"error"`
		Result mcp.CallToolResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	if response.Error != nil {
		return nil, fmt.Errorf("%s: %s", tool, raw)
	}
	return &response.Result, nil
}

func newTestContextServerAt(t *testing.T, baseURL, backupDir string) *Server {
	t.Helper()
	c, err := nodered.NewClient(nodered.Options{BaseURL: baseURL, BackupDir: backupDir})
	if err != nil {
		t.Fatal(err)
	}
	return New(c, Options{Version: "test"})
}
