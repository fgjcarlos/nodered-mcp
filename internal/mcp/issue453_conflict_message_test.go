package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestUpdateNodeConflictExhaustionIsVisibleOnTheToolSurface pins the operator
// end of the bounded retry of issue #453: when every replay of a single-flow
// write is refused with 409 version_mismatch, the MCP tool result carries the
// exhaustion message verbatim instead of a raw 409 or a phantom success.
func TestUpdateNodeConflictExhaustionIsVisibleOnTheToolSurface(t *testing.T) {
	var posts atomic.Int32
	s, _ := serverWithMock(t, func(w http.ResponseWriter, r *http.Request) {
		if serveTestPalette(w, r) {
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/flows":
			// update_node judges the node as it would be deployed, so the
			// palette probe above answers the registered-type check.
			_, _ = w.Write(mockFlowSnapshot(r,
				[]byte(`{"id":"tab1","label":"A","nodes":[{"id":"n1","type":"debug","z":"tab1","x":10,"y":10,"wires":[]}]}`)))
		case r.Method == http.MethodPost && r.URL.Path == "/flows":
			posts.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"version_mismatch"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	response := registeredToolCall(t, s, "update_node", map[string]any{
		"flow_id":    "tab1",
		"node_id":    "n1",
		"properties": `{"name":"renamed"}`,
	})

	if got := posts.Load(); got != 3 {
		t.Errorf("POST /flows attempts = %d, want 3 (one attempt plus two replays); response: %s", got, response)
	}
	var envelope struct {
		Result mcp.CallToolResult `json:"result"`
		Error  any                `json:"error"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error != nil || !envelope.Result.IsError {
		t.Fatalf("the refused write must be reported as a tool error, got %s", response)
	}
	if text := resultFirstText(&envelope.Result); !strings.Contains(text, "another client modified the flows; retry") {
		t.Errorf("tool-visible error must carry the exhaustion message verbatim, got %q", text)
	}
}
