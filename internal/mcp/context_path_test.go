package mcp

import (
	"context"
	"net/http/httptest"
	"testing"
)

func TestSetContext_RequiresExplicitPathOptIn(t *testing.T) {
	rt := &contextRuntime{}
	h := httptest.NewServer(rt)
	defer h.Close()
	s := newTestContextServerAt(t, h.URL, t.TempDir())
	for _, key := range []string{"a.b[0]", "a[0]"} {
		for _, path := range []any{nil, false, "true"} {
			args := map[string]any{"scope": "global", "key": key, "value": "42"}
			if path != nil {
				args["path"] = path
			}
			result, err := callHelperTool(context.Background(), s, "set_context", args)
			if err != nil || !result.IsError || resultFirstText(result) != `key contains "." or "["; pass path: true to write a context path` {
				t.Errorf("key=%q path=%v: result=%+v err=%v", key, path, result, err)
			}
		}
	}
	rt.mu.Lock()
	if len(rt.deployed) != 0 || rt.injects != 0 || len(rt.flows) != 0 {
		t.Errorf("rejected calls changed runtime: deploys=%d injects=%d entries=%d", len(rt.deployed), rt.injects, len(rt.flows))
	}
	rt.mu.Unlock()
	result, err := callHelperTool(context.Background(), s, "set_context", map[string]any{
		"scope": "global", "key": "a.b[0]", "path": true, "value": "42",
	})
	if err != nil || result.IsError {
		t.Fatalf("explicit path opt-in: result=%+v err=%v", result, err)
	}
}
