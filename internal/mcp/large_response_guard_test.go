package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// flowDocJSON returns a GET /flow/:id document with the given number of nodes
// and config nodes.
func flowDocJSON(t *testing.T, nodes, configs int) []byte {
	t.Helper()
	list := func(prefix string, n int) []map[string]string {
		out := make([]map[string]string, 0, n)
		for i := range n {
			out = append(out, map[string]string{"id": fmt.Sprintf("%s%d", prefix, i), "type": "comment"})
		}
		return out
	}
	b, err := json.Marshal(map[string]any{"id": "tab1", "label": "Big", "nodes": list("n", nodes), "configs": list("c", configs)})
	if err != nil {
		t.Fatalf("flowDocJSON: %v", err)
	}
	return b
}

// Issue #510: get_flow follows the same node limit as list_flows, and force
// returns the tab anyway.
func TestGetFlow_LargeTabGuard(t *testing.T) {
	global := `{"id":"global","configs":[{"id":"c1","type":"mqtt-broker"}],` +
		`"subflows":[{"id":"s1","type":"subflow","nodes":[{"id":"n1","type":"comment"},{"id":"n2","type":"comment"}]}]}`
	tests := []struct {
		name    string
		doc     []byte
		limit   int
		force   any
		blocked string // node count in the refusal; empty means the tab is returned
	}{
		{name: "at the limit", doc: flowDocJSON(t, 5, 0), limit: 5},
		{name: "above the limit", doc: flowDocJSON(t, 6, 0), limit: 5, blocked: "6 nodes"},
		{name: "config nodes count", doc: flowDocJSON(t, 4, 2), limit: 5, blocked: "6 nodes"},
		{name: "subflow nodes of the global tab count", doc: []byte(global), limit: 2, blocked: "3 nodes"},
		{name: "force", doc: flowDocJSON(t, 6, 0), limit: 5, force: true},
		{name: "force false", doc: flowDocJSON(t, 6, 0), limit: 5, force: false, blocked: "6 nodes"},
		{name: "default limit", doc: flowDocJSON(t, 201, 0), blocked: "201 nodes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := serverWithMock(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/flow/tab1" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write(tt.doc)
			})
			if tt.limit > 0 {
				s.listFlowsFullThreshold = tt.limit
			}
			args := map[string]any{"flow_id": "tab1"}
			if tt.force != nil {
				args["force"] = tt.force
			}
			res, err := call(t, s.handleGetFlow, args)
			if err != nil {
				t.Fatalf("handleGetFlow: %v", err)
			}
			text := res.Content[0].(mcp.TextContent).Text
			if res.IsError {
				t.Fatalf("unexpected error: %q", text)
			}
			if tt.blocked == "" {
				if !strings.HasPrefix(text, "```json\n") {
					t.Fatalf("want the full tab, got %q", text)
				}
				return
			}
			for _, want := range []string{tt.blocked, "force=true", "search_flows"} {
				if !strings.Contains(text, want) {
					t.Errorf("refusal should mention %q, got %q", want, text)
				}
			}
			if strings.Contains(text, "```json") {
				t.Errorf("refusal should not include the tab, got %q", text)
			}
		})
	}
}

// Issue #510: a resource read takes no arguments, so above the limit it fails
// and names the tools that can answer.
func TestFlowsResource_LargeConfigurationGuard(t *testing.T) {
	read := func(nodes int) (string, error) {
		s := newListFlowsServer(t, buildFlowsJSON(t, nodes), 5)
		got, err := s.handleFlowsResource(context.Background(), mcp.ReadResourceRequest{})
		if err != nil {
			return "", err
		}
		return got[0].(mcp.TextResourceContents).Text, nil
	}

	if text, err := read(5); err != nil || !json.Valid([]byte(text)) {
		t.Fatalf("at the limit: err=%v, text=%q", err, text)
	}
	_, err := read(6)
	if err == nil {
		t.Fatal("above the limit: want an error, got the configuration")
	}
	for _, want := range []string{"6 nodes", "list_flows", "get_flow", "force=true", "MCP_LIST_FLOWS_FULL_THRESHOLD"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should mention %q, got %q", want, err)
		}
	}
}
