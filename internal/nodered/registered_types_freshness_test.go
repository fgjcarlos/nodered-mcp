package nodered

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Issue #465: the registered node-type cache used to live for the whole
// process, so a palette changed outside MCP (editor, CLI) stayed invisible
// until a restart. These tests pin the bounded freshness window that replaced
// it: expired snapshots are refetched before the write is validated, and a
// failed refresh refuses the write instead of validating against stale data.

// fakeClock is the injectable time source for the palette window. Tests move
// it forward explicitly; nothing here sleeps.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_700_000_000, 0)}
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

const paletteFlowSnapshot = `{"rev":"r1","flows":[{"id":"t1","type":"tab"},{"id":"n1","type":"debug","z":"t1","x":10,"y":10,"wires":[]}]}`

// paletteRuntime is a mocked Node-RED admin API whose palette can be changed
// behind the Client's back, exactly as an out-of-band edit would.
type paletteRuntime struct {
	t *testing.T

	mu           sync.Mutex
	types        []string
	failPalette  bool
	paletteReads int
	deploys      int
	installs     int
	flowReads    int
}

func newPaletteRuntime(t *testing.T, types ...string) *paletteRuntime {
	t.Helper()
	return &paletteRuntime{t: t, types: types}
}

// setTypes replaces the palette the runtime serves, simulating a module added
// or removed outside MCP.
func (p *paletteRuntime) setTypes(types ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.types = types
}

func (p *paletteRuntime) setPaletteFailure(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failPalette = fail
}

func (p *paletteRuntime) counts() (paletteReads, deploys, installs int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paletteReads, p.deploys, p.installs
}

func (p *paletteRuntime) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/nodes":
		p.paletteReads++
		if p.failPalette {
			http.Error(w, "admin API unavailable", http.StatusServiceUnavailable)
			return
		}
		body, err := json.Marshal([]map[string][]string{{"types": p.types}})
		if err != nil {
			p.t.Errorf("marshalling palette: %v", err)
			return
		}
		_, _ = w.Write(body)
	case r.Method == http.MethodGet && r.URL.Path == "/flows":
		p.flowReads++
		_, _ = w.Write([]byte(paletteFlowSnapshot))
	case r.Method == http.MethodPost && r.URL.Path == "/nodes":
		p.installs++
		_, _ = w.Write([]byte(`{"name":"installed-module"}`))
	case r.Method == http.MethodPost && r.URL.Path == "/flows":
		p.deploys++
		_, _ = w.Write([]byte(`{"rev":"r2"}`))
	default:
		p.t.Errorf("unexpected runtime request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}
}

// newPaletteClient builds a client on the fixture with a controlled clock and
// a known freshness window, so a test can cross the window instantly.
func newPaletteClient(t *testing.T, rt *paletteRuntime, clock *fakeClock) *Client {
	t.Helper()
	c, _ := newTestClient(t, rt.serve)
	c.now = clock.Now
	c.registeredTypesTTL = 30 * time.Second
	c.backupDir = t.TempDir()
	return c
}

func unregisteredMessage(typ string) string {
	return fmt.Sprintf("node type %q is not registered; use search_nodes to find it or install_node to install it", typ)
}

func assertUnregistered(t *testing.T, err error, typ string) {
	t.Helper()
	if err == nil || err.Error() != unregisteredMessage(typ) {
		t.Fatalf("write of type %q error = %v; want %q", typ, err, unregisteredMessage(typ))
	}
}

// primePalette forces the first palette read by attempting a write whose type
// is not registered, then asserts the cache was filled exactly once.
func primePalette(t *testing.T, c *Client, rt *paletteRuntime, typ string) {
	t.Helper()
	assertUnregistered(t, c.AddNode(context.Background(), "t1", json.RawMessage(`{"id":"p1","type":"`+typ+`","z":"t1","x":1,"y":1,"wires":[]}`)), typ)
	if reads, deploys, _ := rt.counts(); reads != 1 || deploys != 0 {
		t.Fatalf("after priming: palette reads = %d, deploys = %d; want 1, 0", reads, deploys)
	}
}

// Criterion 1: a type added outside MCP is accepted after the window elapses,
// on every write surface that validates node types, with no restart.
func TestRegisteredTypes_OutOfBandAdditionVisibleAfterWindow(t *testing.T) {
	node := func(typ string) json.RawMessage {
		return json.RawMessage(`{"id":"n2","type":"` + typ + `","z":"t1","x":30,"y":30,"wires":[]}`)
	}
	for _, tool := range []string{"add_node", "update_node", "set_flows"} {
		t.Run(tool, func(t *testing.T) {
			rt := newPaletteRuntime(t, "inject", "debug")
			clock := newFakeClock()
			c := newPaletteClient(t, rt, clock)
			ctx := context.Background()

			// The palette is cached from the first validation: before the
			// window passes the newly installed type is genuinely unknown.
			primePalette(t, c, rt, "outofband")

			// The module appears in the runtime outside MCP; only time passes.
			rt.setTypes("inject", "debug", "outofband")
			clock.Advance(31 * time.Second)

			var err error
			switch tool {
			case "add_node":
				err = c.AddNode(ctx, "t1", node("outofband"))
			case "update_node":
				err = c.UpdateNode(ctx, "t1", "n1", map[string]json.RawMessage{"type": json.RawMessage(`"outofband"`)})
			case "set_flows":
				err = c.SetFlows(ctx, []json.RawMessage{
					json.RawMessage(`{"id":"t1","type":"tab"}`),
					node("outofband"),
				})
			}
			if err != nil {
				t.Fatalf("%s rejected an out-of-band type after the window: %v", tool, err)
			}
			if reads, deploys, _ := rt.counts(); reads != 2 || deploys != 1 {
				t.Fatalf("%s: palette reads = %d, deploys = %d; want 2, 1", tool, reads, deploys)
			}
		})
	}
}

// Criterion 2: a type removed outside MCP is refused with the existing message
// once the window elapses, and nothing is deployed.
func TestRegisteredTypes_RemovedTypeRejectedAfterWindow(t *testing.T) {
	rt := newPaletteRuntime(t, "inject", "debug", "oldmod")
	clock := newFakeClock()
	c := newPaletteClient(t, rt, clock)
	ctx := context.Background()

	if err := c.AddNode(ctx, "t1", json.RawMessage(`{"id":"n2","type":"oldmod","z":"t1","x":30,"y":30,"wires":[]}`)); err != nil {
		t.Fatalf("AddNode with a registered type: %v", err)
	}
	if reads, deploys, _ := rt.counts(); reads != 1 || deploys != 1 {
		t.Fatalf("after deploy: palette reads = %d, deploys = %d; want 1, 1", reads, deploys)
	}

	// The module is removed outside MCP; only time passes.
	rt.setTypes("inject", "debug")
	clock.Advance(31 * time.Second)

	assertUnregistered(t,
		c.AddNode(ctx, "t1", json.RawMessage(`{"id":"n3","type":"oldmod","z":"t1","x":40,"y":40,"wires":[]}`)),
		"oldmod")
	if reads, deploys, _ := rt.counts(); reads != 2 || deploys != 1 {
		t.Fatalf("after refusal: palette reads = %d, deploys = %d; want 2, 1 (no new deploy)", reads, deploys)
	}
}

// Criterion 3: writes inside the window reuse the snapshot; the window, not
// the write count, decides when the palette is read again.
func TestRegisteredTypes_ReusesCacheWithinWindow(t *testing.T) {
	rt := newPaletteRuntime(t, "inject")
	clock := newFakeClock()
	c := newPaletteClient(t, rt, clock)
	ctx := context.Background()

	for i := 0; i < 8; i++ {
		typ := fmt.Sprintf("missing-%d", i)
		assertUnregistered(t, c.AddNode(ctx, "t1", json.RawMessage(`{"id":"p","type":"`+typ+`","z":"t1","x":1,"y":1,"wires":[]}`)), typ)
		// 8 writes over 21s stay inside the 30s window.
		clock.Advance(3 * time.Second)
	}
	if reads, deploys, _ := rt.counts(); reads != 1 || deploys != 0 {
		t.Fatalf("inside the window: palette reads = %d, deploys = %d; want 1, 0", reads, deploys)
	}

	// Crossing the window is what forces the next read.
	clock.Advance(31 * time.Second)
	assertUnregistered(t, c.AddNode(ctx, "t1", json.RawMessage(`{"id":"p","type":"missing-x","z":"t1","x":1,"y":1,"wires":[]}`)), "missing-x")
	if reads, _, _ := rt.counts(); reads != 2 {
		t.Fatalf("after the window: palette reads = %d; want 2", reads)
	}
}

// Criterion 4: a failed refresh refuses the write, never validates against the
// stale snapshot, and keeps the wrapped cause in the %w chain.
func TestRegisteredTypes_RefreshFailureRefusesWrite(t *testing.T) {
	for _, tool := range []string{"add_node", "set_flows"} {
		t.Run(tool, func(t *testing.T) {
			rt := newPaletteRuntime(t, "inject", "debug")
			clock := newFakeClock()
			c := newPaletteClient(t, rt, clock)
			ctx := context.Background()

			primePalette(t, c, rt, "never-installed")

			rt.setPaletteFailure(true)
			clock.Advance(31 * time.Second)

			var err error
			switch tool {
			case "add_node":
				// A type the stale snapshot knows is still refused: the write
				// may not be validated against data past its window.
				err = c.AddNode(ctx, "t1", json.RawMessage(`{"id":"n2","type":"debug","z":"t1","x":30,"y":30,"wires":[]}`))
			case "set_flows":
				err = c.SetFlows(ctx, []json.RawMessage{
					json.RawMessage(`{"id":"t1","type":"tab"}`),
					json.RawMessage(`{"id":"n2","type":"debug","z":"t1","x":30,"y":30,"wires":[]}`),
				})
			}
			if err == nil {
				t.Fatalf("%s passed with an unreadable palette", tool)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("%s error does not wrap the runtime failure: %v", tool, err)
			}
			for _, want := range []string{
				"refreshing the node palette",
				"nothing was deployed",
				"list_nodes",
				"retry",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s error = %q; want it to mention %q", tool, err, want)
				}
			}
			if reads, deploys, _ := rt.counts(); reads != 2 || deploys != 0 {
				t.Fatalf("%s: palette reads = %d, deploys = %d; want 2, 0", tool, reads, deploys)
			}
		})
	}
}

// Criterion 5: a successful MCP palette change invalidates immediately; the
// window must not delay it.
func TestRegisteredTypes_InstallNodeInvalidatesImmediately(t *testing.T) {
	rt := newPaletteRuntime(t, "inject", "debug")
	clock := newFakeClock()
	c := newPaletteClient(t, rt, clock)
	ctx := context.Background()

	assertUnregistered(t, c.AddNode(ctx, "t1", json.RawMessage(`{"id":"n2","type":"modx","z":"t1","x":30,"y":30,"wires":[]}`)), "modx")
	if reads, _, _ := rt.counts(); reads != 1 {
		t.Fatalf("palette reads after first refusal = %d; want 1", reads)
	}

	rt.setTypes("inject", "debug", "modx")
	if _, err := c.InstallNode(ctx, "node-red-modx", ""); err != nil {
		t.Fatalf("InstallNode: %v", err)
	}

	// No time passes: the install itself must invalidate the snapshot.
	if err := c.AddNode(ctx, "t1", json.RawMessage(`{"id":"n3","type":"modx","z":"t1","x":50,"y":50,"wires":[]}`)); err != nil {
		t.Fatalf("AddNode after install_node was rejected inside the window: %v", err)
	}
	if reads, deploys, installs := rt.counts(); reads != 2 || deploys != 1 || installs != 1 {
		t.Fatalf("palette reads = %d, deploys = %d, installs = %d; want 2, 1, 1", reads, deploys, installs)
	}
}

// The documented default is 30s and the production clock is time.Now. A Client
// built through NewClient must carry both without any operator-facing flag.
func TestNewClient_PaletteFreshnessDefaults(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	})
	if c.registeredTypesTTL != 30*time.Second {
		t.Errorf("registeredTypesTTL = %v; want 30s", c.registeredTypesTTL)
	}
	if c.now == nil {
		t.Error("now is nil; want the time.Now default")
	}
}
