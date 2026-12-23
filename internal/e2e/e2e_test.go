// Package e2e drives the built binary over stdio against real Node-RED
// versions (issue #523). The rest of the suite uses mocks, and a mock with the
// wrong shape hides a bug instead of finding it.
//
// It needs Docker and is skipped unless E2E_NODERED=1:
//
//	E2E_NODERED=1 go test -count=1 -v ./internal/e2e
//
// Every Node-RED is a disposable container on a random loopback port. NODERED_*
// and MCP_* variables are not passed on, so an existing instance is never used.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// nodeRedImages are the versions under test. They are pinned so that a new
// Node-RED release cannot break an unrelated PR: update them on purpose. Each
// image brings the Node.js version it needs.
var nodeRedImages = []struct{ version, digest string }{
	{"2.0.6", "sha256:ddd05759e91dce9db82d36a3df66011936cc49d59ac329589df379c44e74867e"},
	{"4.0.9", "sha256:0b295b3a14c512548567ca99db631bc37b23bfc79fd009ee8248a610fafdb4b5"},
	{"5.0.12", "sha256:00fffe22270e5d7428240f1ba249dcb5ef7559e2744ffe0878d6d5eb94d032c8"},
}

func TestNodeRed(t *testing.T) {
	if os.Getenv("E2E_NODERED") != "1" {
		t.Skip("set E2E_NODERED=1 to run against real Node-RED versions (needs Docker)")
	}
	binary := buildBinary(t)
	for _, image := range nodeRedImages {
		t.Run(image.version, func(t *testing.T) {
			t.Parallel()
			url := startNodeRed(t, image.version, image.digest)
			s := startServer(t, binary, url)
			s.waitDebugStream(t)

			// The scenarios share one flow, so they run in order and stop at
			// the first failure.
			for _, scenario := range []struct {
				name string
				run  func(*testing.T, *session)
			}{
				{"runtime info", func(t *testing.T, s *session) { testRuntimeInfo(t, s, image.version) }},
				{"edit a flow", testEditFlow},
				{"inject and debug", testInjectAndDebug},
				{"context", testContext},
				{"backup and restore", testBackupAndRestore},
				{"dry run", testDryRun},
			} {
				if !t.Run(scenario.name, func(t *testing.T) { scenario.run(t, s) }) {
					return
				}
			}
		})
	}
}

func testRuntimeInfo(t *testing.T, s *session, version string) {
	var info struct {
		NodeRed struct {
			Version string `json:"version"`
		} `json:"nodeRed"`
		MCP struct {
			CapabilityMatrix map[string]string `json:"capabilityMatrix"`
		} `json:"mcp"`
	}
	s.callJSON(t, "get_runtime_info", nil, &info)
	if info.NodeRed.Version != version {
		t.Errorf("version = %q, want %q", info.NodeRed.Version, version)
	}
	for _, tool := range []string{"inject_node", "set_context", "get_debug_messages"} {
		if got := info.MCP.CapabilityMatrix[tool]; got != "ok" {
			t.Errorf("capability of %s = %q, want ok", tool, got)
		}
	}
}

func testEditFlow(t *testing.T, s *session) {
	s.call(t, "create_flow", map[string]any{"flow": `{"label":"E2E","nodes":[
		{"id":"e2e-inject","type":"inject","name":"","props":[{"p":"payload"}],"payload":"","payloadType":"date","repeat":"","once":false,"x":100,"y":100,"wires":[["e2e-function"]]},
		{"id":"e2e-function","type":"function","name":"stamp","func":"msg.timestamp = '2020-01-01T00:00:00Z';\nreturn msg;","outputs":1,"x":250,"y":100,"wires":[[]]}
	]}`})
	s.tab = s.tabID(t, "E2E")

	s.call(t, "add_node", map[string]any{"flow_id": s.tab, "node": map[string]any{
		"id": "e2e-debug", "type": "debug", "name": "", "active": true, "tosidebar": true,
		"complete": "true", "targetType": "full", "x": 400, "y": 100, "wires": []any{},
	}})
	s.call(t, "connect_nodes", map[string]any{"flow_id": s.tab, "from_id": "e2e-function", "to_id": "e2e-debug"})
	s.call(t, "update_node", map[string]any{"flow_id": s.tab, "node_id": "e2e-function", "properties": `{"name":"renamed"}`})
	diff := s.call(t, "diff_flows", map[string]any{"from": "latest"})
	if !strings.Contains(diff, `"before": "stamp"`) || !strings.Contains(diff, `"after": "renamed"`) || strings.Count(diff, `"before"`) != 1 {
		t.Errorf("diff after the update = %s, want only the new name", diff)
	}
	s.call(t, "add_node", map[string]any{"flow_id": s.tab, "node": map[string]any{
		"id": "e2e-comment", "type": "comment", "name": "temporary", "x": 100, "y": 200, "wires": []any{},
	}})
	s.call(t, "delete_node", map[string]any{"flow_id": s.tab, "node_id": "e2e-comment"})

	nodes := s.nodes(t)
	if len(nodes) != 3 {
		t.Fatalf("the tab has %d nodes, want 3: %v", len(nodes), nodes)
	}
	if got := nodes["e2e-function"].Name; got != "renamed" {
		t.Errorf("name = %q, want renamed", got)
	}
	if got := fmt.Sprint(nodes["e2e-function"].Wires); got != "[[e2e-debug]]" {
		t.Errorf("wires = %s, want [[e2e-debug]]", got)
	}
}

func testInjectAndDebug(t *testing.T, s *session) {
	before := time.Now().Add(-time.Second)
	s.call(t, "inject_node", map[string]any{"id": "e2e-inject", "msg": map[string]any{"payload": map[string]any{"answer": 42}}})

	var messages []struct {
		ReceivedAt time.Time `json:"receivedAt"`
		Data       struct {
			ID  string `json:"id"`
			Msg string `json:"msg"` // Node-RED sends an object as a JSON string (issue #509).
		} `json:"data"`
	}
	text := s.waitFor(t, "get_debug_messages", nil, func(text string) bool { return strings.Contains(text, "debug message(s)") })
	decodeBlock(t, text, &messages)
	if len(messages) != 1 {
		t.Fatalf("got %d debug messages, want 1: %s", len(messages), text)
	}
	got := messages[0]
	if got.Data.ID != "e2e-debug" || !strings.Contains(got.Data.Msg, `"answer":42`) || !strings.Contains(got.Data.Msg, "2020-01-01T00:00:00Z") {
		t.Errorf("debug message = %+v, want the injected payload and the flow's timestamp", got.Data)
	}
	if got.ReceivedAt.Before(before) || got.ReceivedAt.After(time.Now().Add(time.Second)) {
		t.Errorf("receivedAt = %v, want the arrival time", got.ReceivedAt)
	}
	since := map[string]any{"since": got.ReceivedAt.Format(time.RFC3339Nano)}
	if text := s.call(t, "get_debug_messages", since); !strings.Contains(text, "No debug messages match") {
		t.Errorf("since the last message = %q, want no messages", text)
	}
}

func testContext(t *testing.T, s *session) {
	for _, scope := range []map[string]any{{"scope": "global"}, {"scope": "flow", "id": s.tab}} {
		s.call(t, "set_context", with(scope, "key", "e2e", "value", `{"ready":true}`))
		if text := s.call(t, "get_context", with(scope, "key", "e2e")); !strings.Contains(text, `"ready"`) {
			t.Errorf("%v context = %s, want the value just set", scope, text)
		}
	}
	// set_context deploys a temporary helper. None of it may stay behind.
	if nodes := s.nodes(t); len(nodes) != 3 {
		t.Errorf("the tab has %d nodes after set_context, want 3: %v", len(nodes), nodes)
	}
}

func testBackupAndRestore(t *testing.T, s *session) {
	s.call(t, "delete_node", map[string]any{"flow_id": s.tab, "node_id": "e2e-debug"})
	if _, found := s.nodes(t)["e2e-debug"]; found {
		t.Fatal("the node is still there after delete_node")
	}
	var backups []struct {
		Name string `json:"name"`
	}
	s.callJSON(t, "list_backups", nil, &backups)
	if len(backups) == 0 {
		t.Fatal("no backups after several writes")
	}
	s.call(t, "restore_backup", map[string]any{"backup": backups[0].Name})
	if _, found := s.nodes(t)["e2e-debug"]; !found {
		t.Error("the node did not come back after restore_backup")
	}
	if text := s.call(t, "diff_flows", map[string]any{"from": backups[0].Name}); !strings.Contains(text, "are identical") {
		t.Errorf("diff with the restored backup = %s, want none", text)
	}
}

// testDryRun previews each write, makes it, and compares the preview with what
// the write did. It replaces the whole configuration, so it runs last.
func testDryRun(t *testing.T, s *session) {
	for _, write := range []struct {
		tool string
		args map[string]any
	}{
		{"update_flow", map[string]any{"id": s.tab, "flow": `{"id":"` + s.tab + `","label":"E2E","nodes":[
			{"id":"e2e-inject","type":"inject","z":"` + s.tab + `","name":"tick","props":[{"p":"payload"}],"payload":"","payloadType":"date","repeat":"","once":false,"x":100,"y":100,"wires":[["e2e-new"]]},
			{"id":"e2e-new","type":"debug","z":"` + s.tab + `","name":"","x":250,"y":100,"wires":[]}
		]}`}},
		{"set_flows", map[string]any{"flows": `[
			{"id":"` + s.tab + `","type":"tab","label":"Renamed"},
			{"id":"e2e-new","type":"debug","z":"` + s.tab + `","name":"","x":300,"y":100,"wires":[]},
			{"id":"e2e-tab2","type":"tab","label":"Second"},
			{"id":"e2e-group","type":"group","z":"e2e-tab2","name":"g","style":{},"nodes":["e2e-other"],"x":14,"y":19,"w":200,"h":82},
			{"id":"e2e-other","type":"comment","z":"e2e-tab2","g":"e2e-group","name":"c","info":"","x":100,"y":60,"wires":[]}
		]`}},
		{"add_node", map[string]any{"flow_id": s.tab, "node": map[string]any{"id": "e2e-more", "type": "debug", "name": "", "x": 100, "y": 300, "wires": []any{}}}},
		{"update_node", map[string]any{"flow_id": s.tab, "node_id": "e2e-more", "properties": `{"name":"more"}`}},
		{"create_subflow", map[string]any{"subflow": dryRunSubflow("e2e-split", 2)}},
		{"create_subflow", map[string]any{"subflow": `{"id":"e2e-outer","type":"subflow","name":"Outer","info":"","in":[],"out":[],"nodes":[
			{"id":"e2e-nested","type":"subflow:e2e-split","z":"e2e-outer","name":"","x":100,"y":100,"wires":[[],["e2e-outer-debug"]]},
			{"id":"e2e-outer-debug","type":"debug","z":"e2e-outer","name":"","x":300,"y":100,"wires":[]}
		]}`}},
		{"instantiate_subflow", map[string]any{"flow_id": s.tab, "subflow_id": "e2e-split", "params": map[string]any{"id": "e2e-instance", "wires": []any{[]any{}, []any{"e2e-more"}}}}},
		{"connect_nodes", map[string]any{"flow_id": s.tab, "from_id": "e2e-instance", "port": 0, "to_id": "e2e-new"}},
		{"update_subflow", map[string]any{"id": "e2e-split", "subflow": dryRunSubflow("e2e-split", 1), "prune_wires": true}},
		{"delete_node", map[string]any{"flow_id": s.tab, "node_id": "e2e-instance"}},
		{"delete_subflow", map[string]any{"id": "e2e-outer"}},
		{"disable_flow", map[string]any{"id": "e2e-tab2"}},
		{"enable_flow", map[string]any{"id": "e2e-tab2"}},
		{"delete_flow", map[string]any{"id": "e2e-tab2"}},
		{"restore_backup", map[string]any{"backup": "latest"}},
	} {
		saved := s.backups(t)
		var preview, change json.RawMessage
		dryRun := maps.Clone(write.args)
		dryRun["dry_run"] = true
		s.callJSON(t, write.tool, dryRun, &preview)
		if now := s.backups(t); !slices.Equal(now, saved) {
			t.Errorf("the dry run of %s changed the backups: %v, want %v", write.tool, now, saved)
		}
		s.call(t, write.tool, write.args)
		// A write that deploys twice saves two backups: compare with the first.
		first := s.backups(t)[0]
		for _, name := range s.backups(t) {
			if slices.Contains(saved, name) {
				break
			}
			first = name
		}
		s.callJSON(t, "diff_flows", map[string]any{"from": first}, &change)
		if string(preview) != string(change) {
			t.Errorf("%s made\n%s\nand its dry run announced\n%s", write.tool, change, preview)
		}
	}
}

// dryRunSubflow is a definition with one function wired to every output.
func dryRunSubflow(id string, outputs int) string {
	out := strings.Repeat(`,{"x":300,"y":80,"wires":[{"id":"`+id+`-fn","port":0}]}`, outputs)[1:]
	return `{"id":"` + id + `","type":"subflow","name":"Split","info":"","in":[{"x":50,"y":80,"wires":[{"id":"` + id + `-fn"}]}],"out":[` + out + `],"nodes":[
		{"id":"` + id + `-fn","type":"function","z":"` + id + `","name":"","func":"return msg;","outputs":1,"x":150,"y":80,"wires":[[]]}
	]}`
}

// session is one MCP server connected to one Node-RED.
type session struct {
	client *client.Client
	tab    string
}

type node struct {
	ID    string     `json:"id"`
	Name  string     `json:"name"`
	Wires [][]string `json:"wires"`
}

// call runs a tool that must succeed and returns its text.
func (s *session) call(t *testing.T, tool string, args map[string]any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := s.client.CallTool(ctx, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: tool, Arguments: args}})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var text strings.Builder
	for _, content := range res.Content {
		if c, ok := content.(mcp.TextContent); ok {
			text.WriteString(c.Text)
		}
	}
	if res.IsError {
		t.Fatalf("%s: %s", tool, text.String())
	}
	return text.String()
}

func (s *session) callJSON(t *testing.T, tool string, args map[string]any, out any) {
	t.Helper()
	decodeBlock(t, s.call(t, tool, args), out)
}

// waitFor calls a read tool until its text is the expected one.
func (s *session) waitFor(t *testing.T, tool string, args map[string]any, done func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		text := s.call(t, tool, args)
		if done(text) {
			return text
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still %q after 20s", tool, text)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *session) waitDebugStream(t *testing.T) {
	t.Helper()
	s.waitFor(t, "get_debug_messages", nil, func(text string) bool {
		return strings.HasPrefix(text, "Connected to the debug stream")
	})
}

// backups returns the backup names, the newest first.
func (s *session) backups(t *testing.T) []string {
	t.Helper()
	var list []struct {
		Name string `json:"name"`
	}
	s.callJSON(t, "list_backups", nil, &list)
	names := make([]string, 0, len(list))
	for _, b := range list {
		names = append(names, b.Name)
	}
	return names
}

func (s *session) tabID(t *testing.T, label string) string {
	t.Helper()
	var overview struct {
		Tabs []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"tabs"`
	}
	s.callJSON(t, "list_flows", nil, &overview)
	for _, tab := range overview.Tabs {
		if tab.Label == label {
			return tab.ID
		}
	}
	t.Fatalf("no tab labelled %q in %+v", label, overview.Tabs)
	return ""
}

func (s *session) nodes(t *testing.T) map[string]node {
	t.Helper()
	var flow struct {
		Nodes []node `json:"nodes"`
	}
	s.callJSON(t, "get_flow", map[string]any{"flow_id": s.tab}, &flow)
	byID := make(map[string]node, len(flow.Nodes))
	for _, n := range flow.Nodes {
		byID[n.ID] = n
	}
	return byID
}

// decodeBlock decodes the JSON code block of a tool answer.
func decodeBlock(t *testing.T, text string, out any) {
	t.Helper()
	_, block, found := strings.Cut(text, "```json\n")
	block, _, closed := strings.Cut(block, "\n```")
	if !found || !closed {
		t.Fatalf("no JSON block in %q", text)
	}
	if err := json.Unmarshal([]byte(block), out); err != nil {
		t.Fatalf("decoding %q: %v", block, err)
	}
}

// with returns a copy of args with more key-value pairs.
func with(args map[string]any, pairs ...string) map[string]any {
	out := make(map[string]any, len(args)+len(pairs)/2)
	for k, v := range args {
		out[k] = v
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i]] = pairs[i+1]
	}
	return out
}

func buildBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nodered-mcp")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", path, "github.com/fgjcarlos/nodered-mcp/cmd/nodered-mcp").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return path
}

// startNodeRed runs a disposable Node-RED and returns its URL.
func startNodeRed(t *testing.T, version, digest string) string {
	t.Helper()
	image := "nodered/node-red:" + version + "@" + digest
	// Pull first, so a slow download does not count as a slow start.
	docker(t, 5*time.Minute, "pull", "--quiet", image)
	id := docker(t, time.Minute, "run", "--detach", "--rm", "--label", "nodered-mcp-e2e", "--publish", "127.0.0.1::1880", image)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command("docker", "logs", "--tail", "40", id).CombinedOutput()
			t.Logf("Node-RED %s log:\n%s", version, out)
		}
		docker(t, time.Minute, "rm", "--force", "--volumes", id)
	})
	address, _, _ := strings.Cut(docker(t, time.Minute, "port", id, "1880/tcp"), "\n")
	url := "http://" + address

	httpClient := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(time.Minute)
	for {
		resp, err := httpClient.Get(url + "/flows")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return url
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if time.Now().After(deadline) {
			t.Fatalf("Node-RED %s did not start within a minute: %v", version, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func docker(t *testing.T, timeout time.Duration, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// startServer launches the binary over stdio and completes the handshake.
func startServer(t *testing.T, binary, url string) *session {
	t.Helper()
	dir := t.TempDir() // also the working directory, so no .env is loaded
	env := []string{"NODERED_URL=" + url, "NODERED_BACKUP_DIR=" + filepath.Join(dir, "backups"), "MCP_DEBUG_STREAM=true"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "NODERED_") && !strings.HasPrefix(kv, "MCP_") {
			env = append(env, kv)
		}
	}
	command := func(ctx context.Context, name string, env, args []string) (*exec.Cmd, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env, cmd.Dir = env, dir
		return cmd, nil
	}
	c, err := client.NewStdioMCPClientWithOptions(binary, env, nil, transport.WithCommandFunc(command))
	if err != nil {
		t.Fatalf("starting the server: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "e2e", Version: "0"}
	if _, err := c.Initialize(ctx, req); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return &session{client: c}
}
