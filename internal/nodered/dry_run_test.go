package nodered

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The guard under every dry run: whatever a method does, no write leaves.
func TestDryRunRefusesEveryWriteRequest(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	c, err := NewClient(Options{SkipVersionProbe: true, BaseURL: srv.URL, BackupDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithDryRun(context.Background())
	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		if err := c.do(ctx, method, "/flows", nil, nil); err == nil || !strings.Contains(err.Error(), "dry run") {
			t.Errorf("%s = %v, want it refused", method, err)
		}
	}
	// CreateFlow has no dry run of its own, so the guard is what stops it.
	if _, err := c.CreateFlow(ctx, RawFlow(`{"label":"x","nodes":[]}`)); err == nil {
		t.Error("CreateFlow should be refused in a dry run")
	}
	for _, method := range got {
		if method != http.MethodGet {
			t.Errorf("the runtime received %s", method)
		}
	}
}

func TestDryRunDiffOutsideADryRun(t *testing.T) {
	if _, dry := DryRunDiff(context.Background()); dry {
		t.Error("a plain context is not a dry run")
	}
	if diff, dry := DryRunDiff(WithDryRun(context.Background())); !dry || !diff.Empty() {
		t.Errorf("a dry run with no writes = %+v, %v; want an empty difference", diff, dry)
	}
}
