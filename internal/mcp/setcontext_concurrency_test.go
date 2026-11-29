package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// newTestServerAt is a local helper that mirrors newTestServer in
// tools_test.go but with an injected BaseURL — used to point the
// Server at our controlled httptest fixture.
func newTestServerAt(t *testing.T, baseURL, backupDir string) *Server {
	t.Helper()
	c, err := nodered.NewClient(nodered.Options{SkipVersionProbe: true, BaseURL: baseURL, BackupDir: backupDir})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return New(c, Options{Version: "test"})
}

func TestSetContext_SerializesRestoreUntilCleanup(t *testing.T) {
	backupDir := t.TempDir()
	const name = "backup.json"
	if err := os.WriteFile(filepath.Join(backupDir, name), []byte(`[{"type":"tab","id":"restored","label":"Restored"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	rt := &contextRuntime{}
	ackStarted, allowAck, restoreDeployed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/context/node/"):
			close(ackStarted)
			<-allowAck
		case r.Method == "POST" && r.URL.Path == "/flows" && r.Header.Get("Node-RED-Deployment-Type") != "nodes":
			rt.mu.Lock()
			if len(rt.flows) != 0 || len(rt.deployed) != 2 {
				t.Error("restore deployed before the temporary helper was removed")
			}
			rt.mu.Unlock()
			close(restoreDeployed)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rt.ServeHTTP(w, r)
	}))
	defer h.Close()
	released := false
	defer func() {
		if !released {
			close(allowAck)
		}
	}()
	s := newTestContextServerAt(t, h.URL, backupDir)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	setDone, restoreDone := make(chan string, 1), make(chan string, 1)
	go func() {
		res, err := callHelperTool(ctx, s, "set_context", map[string]any{"scope": "global", "key": "answer", "value": "42"})
		if err != nil {
			setDone <- err.Error()
		} else if res.IsError {
			setDone <- resultFirstText(res)
		} else {
			setDone <- ""
		}
	}()
	select {
	case <-ackStarted:
	case <-ctx.Done():
		t.Fatal("context call did not reach the acknowledgement")
	}
	go func() {
		res, err := callHelperTool(ctx, s, "restore_backup", map[string]any{"backup": name})
		if err != nil {
			restoreDone <- err.Error()
		} else if res.IsError {
			restoreDone <- resultFirstText(res)
		} else {
			restoreDone <- ""
		}
	}()
	select {
	case <-restoreDeployed:
		t.Fatal("restore deployed while context write awaited acknowledgement")
	case failure := <-restoreDone:
		t.Fatalf("restore returned before cleanup: %s", failure)
	case <-time.After(25 * time.Millisecond):
	}
	close(allowAck)
	released = true
	for _, stage := range []struct {
		name string
		done <-chan string
	}{{"set_context", setDone}, {"restore_backup", restoreDone}} {
		select {
		case failure := <-stage.done:
			if failure != "" {
				t.Fatalf("%s: %s", stage.name, failure)
			}
		case <-ctx.Done():
			t.Fatalf("%s timed out", stage.name)
		}
	}
	select {
	case <-restoreDeployed:
	default:
		t.Fatal("restore returned without deploying")
	}
}
