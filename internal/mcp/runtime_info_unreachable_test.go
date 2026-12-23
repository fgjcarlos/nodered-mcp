package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// Issue #507: with nothing listening, the tool succeeded and blamed a missing
// endpoint and a closed setting. The password case reaches the runtime through
// the login first, so its failure takes a different path in the client.
func TestHandleGetRuntimeInfo_Unreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()

	for name, opts := range map[string]nodered.Options{
		"no auth":  {BaseURL: "http://urluser:urlsecret@" + host},
		"token":    {BaseURL: srv.URL, Token: "tokensecret"},
		"password": {BaseURL: "http://urluser:urlsecret@" + host, Username: "admin", Password: "passsecret"},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := nodered.NewClient(opts)
			if err != nil {
				t.Fatal(err)
			}
			res, err := call(t, New(c, Options{Version: "test"}).handleGetRuntimeInfo, map[string]any{})
			if err != nil || res == nil || !res.IsError {
				t.Fatalf("want a tool error, got %#v, %v", res, err)
			}
			text := resultFirstText(res)
			for _, want := range []string{"unreachable", "http://" + host, "dial tcp", "NODERED_URL"} {
				if !strings.Contains(text, want) {
					t.Errorf("message does not mention %q: %s", want, text)
				}
			}
			for _, bad := range []string{"secret", "not_mounted", "not mounted", "runtimeState"} {
				if strings.Contains(text, bad) {
					t.Errorf("message must not contain %q: %s", bad, text)
				}
			}
		})
	}
}

// A write that could not log in was never sent, so it must not be reported as
// an outcome that might have happened.
func TestLoginUnreachableIsNotIndeterminate(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c, err := nodered.NewClient(nodered.Options{BaseURL: srv.URL, Username: "admin", Password: "x", BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	err = c.DeleteFlow(t.Context(), "tab1")
	if err == nil || isTransportError(err) {
		t.Errorf("want a failure that is not a transport error, got %v", err)
	}
}

// A probe that got no usable answer proves nothing about the setting or the
// endpoint, so both tools are unknown and the reason names the probe.
func TestHandleGetRuntimeInfo_FailedProbesAreUnknown(t *testing.T) {
	hangUp := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "private body", code) }
	}
	body := func(s string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) }
	}
	const healthy = `{"version":"5.0.1","runtimeState":{"enabled":true}}`

	for _, tt := range []struct {
		name           string
		settings, logs http.HandlerFunc
		tool           string
		want           Capability
		reason         string
	}{
		{"settings 500", status(500), status(404), "set_flows_state", CapUnavailableUnknown, "GET /settings failed: HTTP 500"},
		{"settings not json", body("<html>private body"), status(404), "set_flows_state", CapUnavailableUnknown, "GET /settings failed"},
		{"logs 502", body(healthy), status(502), "get_runtime_logs", CapUnavailableUnknown, "GET /logs failed: HTTP 502"},
		{"logs connection closed", body(healthy), hangUp, "get_runtime_logs", CapUnavailableUnknown, "GET /logs failed"},
		{"logs 404", body(healthy), status(404), "get_runtime_logs", CapEndpointNotMounted, "GET /logs is not mounted"},
		{"setting off", body(`{"version":"5.0.1"}`), status(404), "set_flows_state", CapSettingDisabled, "false or absent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := serverWithMockVersionProbe(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/settings":
					tt.settings(w, r)
				case "/logs":
					tt.logs(w, r)
				default:
					http.NotFound(w, r)
				}
			})
			res, err := call(t, s.handleGetRuntimeInfo, map[string]any{})
			if err != nil || res.IsError {
				t.Fatalf("want the matrix, got %#v, %v", res, err)
			}
			text := res.Content[0].(mcp.TextContent).Text
			var info runtimeInfo
			if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(text, "```json\n"), "\n```")), &info); err != nil {
				t.Fatal(err)
			}
			if got := info.MCP.CapabilityMatrix[tt.tool]; got != string(tt.want) {
				t.Errorf("%s = %q, want %q", tt.tool, got, tt.want)
			}
			if got := info.MCP.CapabilityGuidance[tt.tool].Reason; !strings.Contains(got, tt.reason) {
				t.Errorf("%s reason = %q, want it to contain %q", tt.tool, got, tt.reason)
			}
			if strings.Contains(text, "private body") {
				t.Errorf("the response body leaked into the report: %s", text)
			}
		})
	}
}

// The unreachable message says to call again. A runtime that has come up since
// must then be recognized, although the client still remembers the failed
// version probe.
func TestHandleGetRuntimeInfo_RecognizesARuntimeThatCameUp(t *testing.T) {
	var up atomic.Bool
	s, _ := serverWithMockVersionProbe(t, func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		if r.URL.Path == "/settings" {
			_, _ = w.Write([]byte(`{"version":"5.0.1"}`))
			return
		}
		http.NotFound(w, r)
	})
	if v := s.nrClient.NodeRedVersion(t.Context()); v.Known {
		t.Fatal("the version must be unknown while the runtime is down")
	}
	if res, _ := call(t, s.handleGetRuntimeInfo, map[string]any{}); !res.IsError {
		t.Fatal("want an error while the runtime is down")
	}
	up.Store(true)
	res, _ := call(t, s.handleGetRuntimeInfo, map[string]any{})
	if text := resultFirstText(res); res.IsError || !strings.Contains(text, `"version": "5.0.1"`) || !strings.Contains(text, `"get_diagnostics": "ok"`) {
		t.Errorf("the runtime that came up was not recognized: %s", text)
	}
}
