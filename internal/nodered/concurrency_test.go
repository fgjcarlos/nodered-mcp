package nodered

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestConcurrentMutationsAreSerialized covers issue #28: multiple
// tools/call requests fired in parallel used to race on the read-modify-
// write path. The serialized version still allows each call to complete
// successfully (no error from lost-write or 409 conflict), and the order
// is well-defined rather than dependent on goroutine scheduling.
//
// Without writeMu this test was timing-sensitive: a slow handler caused
// one handler to overwrite another's write while both reported success.
func TestConcurrentMutationsAreSerialized(t *testing.T) {
	var writes atomic.Int64
	var runtimeMu sync.Mutex
	tab := []byte(`{"id":"tabA","label":"A","nodes":[{"id":"n1","type":"inject","z":"tabA","x":1,"y":1,"wires":[]}]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveTestPalette(w, r) {
			return
		}
		runtimeMu.Lock()
		defer runtimeMu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/flow/tabA":
			// Slightly slow so the goroutines pile up at the lock, not at the socket.
			time.Sleep(2 * time.Millisecond)
			_, _ = w.Write(tab)
		case r.Method == "GET" && r.URL.Path == "/flows":
			// Backup snapshot fetch.
			_, _ = w.Write(testRevisionedTab(t, string(tab)))
		case r.Method == "POST" && r.URL.Path == "/flows":
			// Retain each edit so a missing lock also loses nodes visibly.
			body, _ := io.ReadAll(r.Body)
			tab = testNestedDeployment(t, body, "tabA")
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(Options{BaseURL: srv.URL, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	const N = 10
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Unique id per goroutine so the duplicate-id guard cannot fire;
			// we are testing serialization, not the guard.
			node := []byte(`{"id":"concurrent_` + intToStr(i) +
				`","type":"inject","z":"tabA","x":1,"y":1,"wires":[]}`)
			if err := c.AddNode(context.Background(), "tabA", []byte(node)); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent AddNode failed: %v", err)
	}

	if got := nodeCount(t, RawFlow(tab)); got != N+1 {
		t.Errorf("expected %d retained nodes, got %d", N+1, got)
	}
	if got := writes.Load(); got != int64(N) {
		t.Errorf("expected %d POSTs, got %d (some were lost to a race)", N, got)
	}
}

// revisionConflictRuntime models a runtime another client also writes to: a
// deployment carrying a revision the runtime has moved past is refused with
// 409 version_mismatch, exactly as Node-RED does. Between one caller's read
// and its write the other client lands one change, so every write meets one
// conflict before it succeeds, and no write is lost (issue #453).
type revisionConflictRuntime struct {
	mu       sync.Mutex
	state    []json.RawMessage
	rev      int
	external int // how many changes the other client has landed
	stale    int // deployments refused with 409
	accepted int // deployments the runtime applied
	pending  bool
	// other is the change the other client lands right after a read.
	other  func(state []json.RawMessage, round int) []json.RawMessage
	server *httptest.Server
}

func newRevisionConflictRuntime(t *testing.T, state string, other func([]json.RawMessage, int) []json.RawMessage) *revisionConflictRuntime {
	t.Helper()
	rt := &revisionConflictRuntime{state: FlowArray(RawFlow(state)), other: other}
	rt.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveTestPalette(w, r) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/flows":
			rt.mu.Lock()
			body, _ := json.Marshal(revisionedFlows{Rev: fmt.Sprintf("rev-%d", rt.rev), Flows: rt.state})
			if !rt.pending {
				// The other client wins the race right after the read.
				rt.external++
				rt.state = rt.other(rt.state, rt.external)
				rt.rev++
				rt.pending = true
			}
			rt.mu.Unlock()
			_, _ = w.Write(body)
		case r.Method == http.MethodPost && r.URL.Path == "/flows":
			var body revisionedFlows
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding deployment: %v", err)
			}
			rt.mu.Lock()
			defer rt.mu.Unlock()
			if body.Rev != fmt.Sprintf("rev-%d", rt.rev) {
				rt.stale++
				http.Error(w, `{"code":"version_mismatch"}`, http.StatusConflict)
				return
			}
			rt.state, rt.rev, rt.pending = body.Flows, rt.rev+1, false
			rt.accepted++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(rt.server.Close)
	return rt
}

// setNodeField returns the configuration with one node's string field replaced.
func setNodeField(t *testing.T, state []json.RawMessage, id, key, value string) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, 0, len(state))
	for _, raw := range state {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("decoding entry: %v", err)
			out = append(out, raw)
			continue
		}
		if nodeID(m) == id {
			m[key], _ = json.Marshal(value)
			raw, _ = json.Marshal(m)
		}
		out = append(out, raw)
	}
	return out
}

// TestConcurrentSingleFlowWritesConverge covers issue #453's acceptance
// criteria: 24 single-flow writes on different nodes all succeed, none is
// lost, and the other client's own change survives them all.
func TestConcurrentSingleFlowWritesConverge(t *testing.T) {
	const writers = 24
	entries := []string{`{"id":"tabA","type":"tab","label":"A"}`}
	for i := 0; i < writers; i++ {
		entries = append(entries, fmt.Sprintf(
			`{"id":"n%d","type":"inject","z":"tabA","x":%d,"y":1,"name":"base","wires":[]}`, i, i))
	}
	entries = append(entries, `{"id":"ext","type":"debug","z":"tabA","x":0,"y":2,"name":"base"}`)
	rt := newRevisionConflictRuntime(t, "["+strings.Join(entries, ",")+"]",
		func(state []json.RawMessage, round int) []json.RawMessage {
			// A change on a node no write targets: it must survive every write.
			return setNodeField(t, state, "ext", "name", fmt.Sprintf("external-%d", round))
		})
	c := clientWithBackup(t, rt.server.URL)

	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			patch := map[string]json.RawMessage{"name": json.RawMessage(fmt.Sprintf(`"writer-%d"`, i))}
			if err := c.UpdateNode(context.Background(), "tabA", fmt.Sprintf("n%d", i), patch); err != nil {
				errs <- fmt.Errorf("node n%d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent UpdateNode failed: %v", err)
	}

	rt.mu.Lock()
	final, stale, accepted, external := rt.state, rt.stale, rt.accepted, rt.external
	rt.mu.Unlock()
	byID := map[string]map[string]any{}
	for _, raw := range final {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		byID[fmt.Sprint(m["id"])] = m
	}
	for i := 0; i < writers; i++ {
		if got := byID[fmt.Sprintf("n%d", i)]["name"]; got != fmt.Sprintf("writer-%d", i) {
			t.Errorf("write on n%d was lost: name = %v, want writer-%d", i, got, i)
		}
	}
	if got := byID["ext"]["name"]; got != fmt.Sprintf("external-%d", external) {
		t.Errorf("the other client's change was lost: ext name = %v, want external-%d", got, external)
	}
	if accepted != writers {
		t.Errorf("accepted deployments = %d, want %d", accepted, writers)
	}
	if stale != writers {
		t.Errorf("refused deployments = %d, want %d (every write meets one conflict)", stale, writers)
	}
}

// intToStr avoids importing strconv just for one test helper.
func intToStr(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
