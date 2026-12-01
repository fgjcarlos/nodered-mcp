package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// injectFixture answers the inject_node lookup with one inject node and
// records the body of every fire request.
func injectFixture(t *testing.T) (*Server, *[]byte) {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/flows":
			_, _ = w.Write([]byte(`[{"id":"t","type":"tab"},{"id":"n1","type":"inject","z":"t","wires":[],"x":1,"y":1}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/inject/n1":
			body, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := nodered.NewClient(nodered.Options{SkipVersionProbe: true, BaseURL: srv.URL, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return New(c, Options{Version: "test"}), &body
}

// Issue #459/S1: `msg` is the message the inject sends — every field lands on
// the message downstream, not only its payload. `payload` stays accepted as a
// deprecated shortcut for msg.payload, and msg wins when both are passed.
func TestIssue459_InjectNodeMsgParameter(t *testing.T) {
	s, body := injectFixture(t)

	tool := func(name string) *mcp.Tool {
		t.Helper()
		for i := range s.tools {
			if s.tools[i].Name == name {
				return &s.tools[i]
			}
		}
		t.Fatalf("tool %s is not registered", name)
		return nil
	}
	inject := tool("inject_node")
	if _, ok := inject.InputSchema.Properties["msg"]; !ok {
		t.Errorf("inject_node schema has no msg property: %v", keysOfSchema(inject.InputSchema.Properties))
	}
	if desc := fmt.Sprint(inject.InputSchema.Properties["payload"]); !strings.Contains(desc, "eprecated") {
		t.Errorf("inject_node payload property should be marked deprecated, got %q", desc)
	}

	cases := []struct {
		name string
		args map[string]any
		want string // the message body, trigger excluded, as canonical JSON
	}{
		{
			name: "msg is the whole message",
			args: map[string]any{"id": "n1", "msg": map[string]any{"topic": "t", "payload": map[string]any{"a": 1}}},
			want: `{"payload":{"a":1},"topic":"t"}`,
		},
		{
			name: "payload is a shortcut for msg.payload",
			args: map[string]any{"id": "n1", "payload": map[string]any{"a": 1}},
			want: `{"payload":{"a":1}}`,
		},
		{
			name: "msg wins over payload",
			args: map[string]any{"id": "n1", "msg": map[string]any{"payload": "from-msg"}, "payload": map[string]any{"b": 2}},
			want: `{"payload":"from-msg"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*body = nil
			res, err := s.handleInjectNode(context.Background(), mcp.CallToolRequest{
				Params: mcp.CallToolParams{Arguments: tc.args},
			})
			if err != nil {
				t.Fatalf("handleInjectNode: %v", err)
			}
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Content[0].(mcp.TextContent).Text)
			}
			if len(*body) == 0 {
				t.Fatal("the fire request carried no body")
			}
			sent := map[string]json.RawMessage{}
			if err := json.Unmarshal(*body, &sent); err != nil {
				t.Fatalf("body is not a JSON object: %v (%s)", err, *body)
			}
			trigger, ok := sent["__user_inject_props__"]
			if !ok || string(trigger) != "[]" {
				t.Errorf(`__user_inject_props__ = %s, want []`, trigger)
			}
			delete(sent, "__user_inject_props__")
			got, err := json.Marshal(sent)
			if err != nil {
				t.Fatalf("re-encoding the body: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("message = %s, want %s", got, tc.want)
			}
		})
	}
}

func keysOfSchema(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Issue #459/S2: every debug message carries its own time. Node-RED's message
// timestamp wins when the flow put one on the message; otherwise the arrival
// time recorded for that message is used, and the oldest-first order holds.
func TestIssue459_DebugMessagesCarryTheirOwnTimestamp(t *testing.T) {
	timestamps := []string{"2026-11-26T10:00:00Z", "2026-11-26T10:00:05Z"}
	frame := `[
		{"topic":"debug","data":{"msg":{"payload":1,"timestamp":"2026-11-26T10:00:00Z"}}},
		{"topic":"debug","data":{"msg":{"payload":2,"timestamp":"2026-11-26T10:00:05Z"}}},
		{"topic":"debug","data":{"msg":{"payload":3}}}
	]`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil { // the subscribe frame
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(frame))
		<-r.Context().Done()
	}))
	defer srv.Close()

	c, err := nodered.NewClient(nodered.Options{SkipVersionProbe: true, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	tail, err := nodered.NewDebugTail(c, 10)
	if err != nil {
		t.Fatalf("NewDebugTail: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tail.Run(ctx)

	s := &Server{nrClient: c, debugStream: true, debugTail: tail}

	// Poll the tool itself (not the tail's storage) until the batch lands.
	deadline := time.Now().Add(5 * time.Second)
	var text string
	for {
		res, err := s.handleGetDebugMessages(context.Background(), mcp.CallToolRequest{})
		if err != nil {
			t.Fatalf("handleGetDebugMessages: %v", err)
		}
		text = res.Content[0].(mcp.TextContent).Text
		if strings.Contains(text, "3 debug message(s)") || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(text, "3 debug message(s)") {
		t.Fatalf("the batch never arrived: %q", text)
	}

	var messages []struct {
		ReceivedAt time.Time       `json:"receivedAt"`
		Data       json.RawMessage `json:"data"`
	}
	start := strings.Index(text, "```json\n")
	end := strings.LastIndex(text, "\n```")
	if start < 0 || end < 0 {
		t.Fatalf("no JSON block in the reply: %q", text)
	}
	if err := json.Unmarshal([]byte(text[start+len("```json\n"):end]), &messages); err != nil {
		t.Fatalf("decoding the debug messages: %v", err)
	}
	if len(messages) != 3 {
		t.Fatalf("got %d messages, want 3", len(messages))
	}
	for i, want := range timestamps {
		if got := messages[i].ReceivedAt.UTC().Format(time.RFC3339); got != want {
			t.Errorf("message %d receivedAt = %s, want the message's own timestamp %s", i, got, want)
		}
	}
	// The third message carried no timestamp of its own: it keeps its arrival
	// time, which is recent rather than zero.
	if messages[2].ReceivedAt.IsZero() || time.Since(messages[2].ReceivedAt) > time.Minute {
		t.Errorf("message 3 receivedAt = %v, want its arrival time", messages[2].ReceivedAt)
	}
	// Oldest first: the payloads keep the order they arrived in.
	for i, want := range []string{`"payload": 1`, `"payload": 2`, `"payload": 3`} {
		if !strings.Contains(string(messages[i].Data), want) {
			t.Errorf("message %d = %s, want it to carry %s", i, messages[i].Data, want)
		}
	}
}

// Issue #459/S3: group, comment and tab nodes never publish a runtime status,
// so the flow view drops them; a node with no status says "no status" rather
// than "unknown", which reads like an answered query.
func TestIssue459_GetNodeStatusOmitsStatuslessNodes(t *testing.T) {
	flow := `{"id":"tab1","type":"tab","nodes":[
		{"id":"g1","type":"group","z":"tab1"},
		{"id":"c1","type":"comment","z":"tab1"},
		{"id":"t2","type":"tab"},
		{"id":"n1","type":"inject","z":"tab1","wires":[]}
	]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/flow/tab1" {
			_, _ = w.Write([]byte(flow))
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c, err := nodered.NewClient(nodered.Options{SkipVersionProbe: true, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	tail, err := nodered.NewStatusTail(c)
	if err != nil {
		t.Fatalf("NewStatusTail: %v", err)
	}
	tail.ConsumeForTest([]byte(`[{"topic":"status/n1","data":{"text":"ready","fill":"green","shape":"dot"}}]`))
	s := &Server{nrClient: c, debugStream: true, statusTail: tail}

	t.Run("statusless types are excluded", func(t *testing.T) {
		res, err := s.handleGetNodeStatus(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Arguments: map[string]any{"flow_id": "tab1"}},
		})
		if err != nil {
			t.Fatalf("handleGetNodeStatus: %v", err)
		}
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Content[0].(mcp.TextContent).Text)
		}
		text := res.Content[0].(mcp.TextContent).Text
		if !strings.Contains(text, "Status of 1 node(s)") {
			t.Errorf("status of %d node(s) reported, want 1: %q", strings.Count(text, "\n- "), text)
		}
		if !strings.Contains(text, `Node "n1": status=connected`) {
			t.Errorf("n1's status is missing: %q", text)
		}
		for _, id := range []string{"g1", "c1", "t2"} {
			if strings.Contains(text, id) {
				t.Errorf("%s (a type that publishes no status) is still listed: %q", id, text)
			}
		}
	})

	t.Run("no status instead of unknown", func(t *testing.T) {
		res, err := s.handleGetNodeStatus(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Arguments: map[string]any{"node_id": "n_never_seen"}},
		})
		if err != nil {
			t.Fatalf("handleGetNodeStatus: %v", err)
		}
		text := res.Content[0].(mcp.TextContent).Text
		if !strings.Contains(text, "no status") {
			t.Errorf("expected %q in the reply, got %q", "no status", text)
		}
		if strings.Contains(text, "unknown") {
			t.Errorf("the reply still says %q: %q", "unknown", text)
		}
	})
}

// Issue #459/S4: list_subflows must not HTML-escape the JSON it returns, so a
// filter such as "payload > 5" reads as written instead of "\u003e".
func TestIssue459_ListSubflowsDoesNotEscapeHTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/flow/global" {
			_, _ = w.Write([]byte(`{"id":"global","subflows":[{"id":"sf1","type":"subflow","name":"a > b"}],"configs":[]}`))
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c, err := nodered.NewClient(nodered.Options{SkipVersionProbe: true, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	s := New(c, Options{Version: "test"})

	res, err := s.handleListSubflows(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("handleListSubflows: %v", err)
	}
	text := res.Content[0].(mcp.TextContent).Text
	if !strings.Contains(text, `"name": "a > b"`) {
		t.Errorf("the subflow name was not returned as written: %q", text)
	}
	if strings.Contains(text, `\u003e`) {
		t.Errorf("the JSON is HTML-escaped: %q", text)
	}
}
