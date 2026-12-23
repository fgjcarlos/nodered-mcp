package nodered

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestListBackups_NewestFirstAndFilters(t *testing.T) {
	dir := t.TempDir()
	// Timestamped names sort chronologically; write out of order on purpose.
	for _, name := range []string{
		"flows-20250101-120000.000.json",
		"flows-20250103-120000.000.json",
		"flows-20250102-120000.000.json",
		"not-a-backup.txt", // must be ignored
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("[]"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: dir})
	got, err := c.ListBackups()
	if err != nil {
		t.Fatalf("ListBackups: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 backups (txt ignored), got %d", len(got))
	}
	if got[0].Name != "flows-20250103-120000.000.json" {
		t.Errorf("expected newest first, got %s", got[0].Name)
	}
}

func TestListBackups_NoDir(t *testing.T) {
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: filepath.Join(t.TempDir(), "nope")})
	got, err := c.ListBackups()
	if err != nil {
		t.Fatalf("expected nil error for missing dir, got %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected no backups, got %d", len(got))
	}
}

func TestReadBackup_RejectsPathTraversal(t *testing.T) {
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: t.TempDir()})
	for _, bad := range []string{"", "..", "../secret", `..\secret`, "sub/flows.json", `sub\flows.json`} {
		if _, err := c.ReadBackup(bad); err == nil {
			t.Errorf("expected ReadBackup(%q) to be rejected", bad)
		}
	}
}

func TestRestoreFlows_SnapshotsThenFullDeploy(t *testing.T) {
	dir := t.TempDir()
	var deployType string
	var postBody []byte
	var backedUp bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/flows":
			backedUp = true // pre-restore snapshot fetch
			_, _ = w.Write([]byte(`[{"id":"cur","type":"tab","label":"Current"}]`))
		case r.Method == "POST" && r.URL.Path == "/flows":
			deployType = r.Header.Get("Node-RED-Deployment-Type")
			postBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	c, _ := NewClient(Options{BaseURL: srv.URL, Token: "t", BackupDir: dir})

	// A backup taken as the {rev,flows} envelope: the stale rev must NOT be
	// forwarded (we POST a bare array instead).
	backup := RawFlow(`{"rev":"stale","flows":[{"id":"old","type":"tab","label":"Restored"}]}`)
	if err := c.RestoreFlows(context.Background(), backup); err != nil {
		t.Fatalf("RestoreFlows: %v", err)
	}

	if !backedUp {
		t.Error("restore did not snapshot the current config first")
	}
	if deployType != "full" {
		t.Errorf("expected full deployment header, got %q", deployType)
	}
	if containsJSON(postBody, "stale") {
		t.Errorf("stale rev leaked into POST body: %s", postBody)
	}
	if !containsJSON(postBody, `"label":"Restored"`) {
		t.Errorf("restored flow missing from POST body: %s", postBody)
	}
	// The pre-restore snapshot should be on disk.
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("expected 1 pre-restore backup, got %d", len(entries))
	}
}

func TestRestoreFlows_RejectsGarbageBackup(t *testing.T) {
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: t.TempDir()})
	if err := c.RestoreFlows(context.Background(), RawFlow(`"just a string"`)); err == nil {
		t.Fatal("expected RestoreFlows to reject a backup with no flow array")
	}
}

// TestSnapshotFlows_ConcurrentWritesHaveDistinctFilenames pins the fix for
// #98: backup filenames used millisecond resolution, so concurrent writes
// within the same ms silently overwrote each other (empirically: 20
// concurrent writes produced 7 files). Nanosecond resolution makes collisions
// vanishingly unlikely. We burst N goroutines and assert the backup dir
// ends up with exactly N distinct files — i.e. zero collisions.
func TestSnapshotFlows_ConcurrentWritesHaveDistinctFilenames(t *testing.T) {
	const N = 50

	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")

	srv := changingFlowsServer(t)

	c, _ := NewClient(Options{BaseURL: srv.URL, Token: "t", BackupDir: backupDir})
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.snapshotFlows(ctx)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != N {
		t.Fatalf("expected %d distinct backups, got %d (collisions still happening)", N, len(entries))
	}
}

// TestSnapshotFlows_FileAndDirModeOwnerOnly covers the third invariant
// of #70: the backup file is owner-only (0o600) and, when the
// directory is created, it is owner-only (0o700). Skipped on Windows
// where the POSIX mode bits are not honoured the same way.
func TestSnapshotFlows_FileAndDirModeOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows mode bits differ; permission tests run on Unix only")
	}
	dir := t.TempDir()
	// Place the backup dir one level down so the test exercises
	// MkdirAll and the file write together, not just the write.
	backupDir := filepath.Join(dir, "backups")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	c, _ := NewClient(Options{BaseURL: srv.URL, Token: "t", BackupDir: backupDir})

	if _, err := c.snapshotFlows(context.Background()); err != nil {
		t.Fatalf("snapshotFlows: %v", err)
	}

	dirInfo, err := os.Stat(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if dp := dirInfo.Mode().Perm(); dp != 0o700 {
		t.Errorf("backup dir perm: expected 0o700, got %04o", dp)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 backup, got %d", len(entries))
	}
	info, err := os.Stat(filepath.Join(backupDir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if fp := info.Mode().Perm(); fp != 0o600 {
		t.Errorf("backup file perm: expected 0o600, got %04o", fp)
	}
}

// TestSnapshotFlows_RetentionPrunesOldBackups covers issue #109: with keep=3
// and 5 snapshots written, only the 3 most recent files must remain.
func TestSnapshotFlows_RetentionPrunesOldBackups(t *testing.T) {
	const keep = 3
	const total = 5

	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")

	srv := changingFlowsServer(t)

	c, _ := NewClient(Options{BaseURL: srv.URL, BackupDir: backupDir, BackupKeep: keep})
	ctx := context.Background()

	for i := 0; i < total; i++ {
		if _, err := c.snapshotFlows(ctx); err != nil {
			t.Fatalf("snapshotFlows %d: %v", i, err)
		}
	}

	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, e := range entries {
		if !e.IsDir() {
			count++
		}
	}
	if count != keep+1 {
		t.Errorf("expected rolling window plus session-start backup (%d files), got %d", keep+1, count)
	}
	backups, err := c.ListBackups()
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) == 0 {
		t.Fatal("latest backup was pruned")
	}
	if _, err := c.ReadBackup(backups[0].Name); err != nil {
		t.Errorf("latest backup cannot be read: %v", err)
	}
}

// TestSnapshotFlows_ZeroKeepDisablesRetention covers issue #109: when
// BackupKeep is -1 (the sentinel that config maps from NODERED_BACKUP_KEEP=0),
// all backups must be retained (no pruning).
func TestSnapshotFlows_PreservesSessionStartAndLatestWhenKeepIsOne(t *testing.T) {
	dir := t.TempDir()
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: dir, BackupKeep: 1})

	first, err := c.saveFlowSnapshot(RawFlow(`[{"id":"before-session","type":"tab"}]`))
	if err != nil {
		t.Fatal(err)
	}
	var latest string
	for _, id := range []string{"middle", "latest"} {
		latest, err = c.saveFlowSnapshot(RawFlow(`[{"id":"` + id + `","type":"tab"}]`))
		if err != nil {
			t.Fatal(err)
		}
	}

	backups, err := c.ListBackups()
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 2 {
		t.Fatalf("keep=1 must retain the session start and latest snapshot; got %d: %+v", len(backups), backups)
	}
	for _, name := range []string{filepath.Base(first), filepath.Base(latest)} {
		if _, err := c.ReadBackup(name); err != nil {
			t.Errorf("required backup %q cannot be read: %v", name, err)
		}
	}
}

func TestSnapshotFlows_NeverPrunesNewWriteWhenExistingTimestampIsAhead(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "flows-99990101-000000.000000000-000001.json"), []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: dir, BackupKeep: 1})
	if _, err := c.saveFlowSnapshot(RawFlow(`[{"id":"first","type":"tab"}]`)); err != nil {
		t.Fatal(err)
	}
	latest, err := c.saveFlowSnapshot(RawFlow(`[{"id":"latest","type":"tab"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadBackup(filepath.Base(latest)); err != nil {
		t.Fatalf("newly written snapshot was immediately pruned: %v", err)
	}
}

func TestOpenSnapshotFile_RetriesExistingNameWithoutOverwrite(t *testing.T) {
	dir := t.TempDir()
	stamp := "20261130-120000.000000000"
	serial := int64(1_798_000_000_000_000_000)
	conflict := fmt.Sprintf("flows-%s-%019d.json", stamp, serial)
	conflictPath := filepath.Join(dir, conflict)
	if err := os.WriteFile(conflictPath, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}

	file, name, err := openSnapshotFile(dir, stamp, serial)
	if err != nil {
		t.Fatal(err)
	}
	if name == conflict || backupSerial(t, name) != uint64(serial+1) {
		t.Fatalf("exclusive creation did not increment the tied serial: got %q", name)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(conflictPath)
	if err != nil || string(contents) != "existing" {
		t.Fatalf("collision overwrote the pre-existing snapshot: %q, %v", contents, err)
	}
}

func TestSnapshotFlows_SeparateProcessesKeepDistinctSnapshots(t *testing.T) {
	dir := t.TempDir()
	const processes = 2
	var wg sync.WaitGroup
	errs := make(chan error, processes)
	for i := 0; i < processes; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestSnapshotFlowsSubprocessWriter$")
			cmd.Env = append(os.Environ(), "BACKUP_SUBPROCESS_DIR="+dir)
			if output, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("backup subprocess: %w: %s", err, output)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != processes*20 {
		t.Fatalf("expected %d distinct snapshots from independent processes, got %d", processes*20, len(entries))
	}
}

func TestSnapshotFlows_SequentialProcessesDoNotShareSessionPin(t *testing.T) {
	dir := t.TempDir()
	run := func(mode string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestSnapshotFlowsSubprocessWriter$")
		cmd.Env = append(os.Environ(), "BACKUP_SUBPROCESS_DIR="+dir, "BACKUP_SUBPROCESS_MODE="+mode)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("backup subprocess %s: %v: %s", mode, err, output)
		}
	}
	run("first")
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: dir})
	previous, err := c.ListBackups()
	if err != nil || len(previous) != 2 {
		t.Fatalf("first process did not preserve session start and rolling backup: %+v, %v", previous, err)
	}
	oldSessionStart := previous[1].Name
	previousMaxSerial := backupSerial(t, previous[0].Name)
	run("next")
	current, err := c.ListBackups()
	if err != nil || len(current) != 1 {
		t.Fatalf("sequential process inherited old session pin: %+v, %v", current, err)
	}
	if current[0].Name == oldSessionStart {
		t.Fatalf("sequential process kept stale session pin %q", oldSessionStart)
	}
	currentSerial := backupSerial(t, current[0].Name)
	if currentSerial <= previousMaxSerial {
		t.Fatalf("sequential process suffix restarted/reused: previous max=%d current=%d", previousMaxSerial, currentSerial)
	}
}

func backupSerial(t *testing.T, name string) uint64 {
	t.Helper()
	parts := strings.Split(strings.TrimSuffix(name, ".json"), "-")
	suffix := parts[len(parts)-1]
	if len(suffix) != 19 {
		t.Fatalf("backup suffix %q is not a fixed-width epoch-nanosecond serial", suffix)
	}
	serial, err := strconv.ParseUint(suffix, 10, 64)
	if err != nil {
		t.Fatalf("parse backup serial from %q: %v", name, err)
	}
	return serial
}

func TestSnapshotFlowsSubprocessWriter(t *testing.T) {
	dir := os.Getenv("BACKUP_SUBPROCESS_DIR")
	if dir == "" {
		return
	}
	count, keep := 20, -1
	switch os.Getenv("BACKUP_SUBPROCESS_MODE") {
	case "first":
		count, keep = 3, 1
	case "next":
		count, keep = 1, 1
	}
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: dir, BackupKeep: keep})
	for i := 0; i < count; i++ {
		if _, err := c.saveFlowSnapshot(RawFlow(fmt.Sprintf(`[{"id":"%d-%d"}]`, os.Getpid(), i))); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBackupReadErrorsRedactPathsAndKeepClassification(t *testing.T) {
	root := t.TempDir()
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: root})
	_, err := c.ReadBackup("missing.json")
	if !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "missing.json") {
		t.Errorf("ReadBackup error lost classification or exposed its path: %v", err)
	}

	// An embedded NUL is rejected as an invalid path on both Unix and Windows;
	// unlike a regular file used as a directory, it cannot become ErrNotExist.
	c.backupDir = filepath.Join(root, "not-a-directory\x00")
	_, err = c.ListBackups()
	escapedRoot := strings.ReplaceAll(root, `\`, `\\`)
	if err == nil || strings.Contains(err.Error(), root) || strings.Contains(err.Error(), escapedRoot) || !strings.Contains(err.Error(), "not-a-directory") {
		t.Errorf("ListBackups error did not redact path: %v", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Errorf("ListBackups error classification lost *os.PathError: %T %v", err, err)
	}
}

func TestSnapshotFlows_BackupErrorsRedactPathsAndKeepClassification(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	backupDir := filepath.Join(root, "not-a-directory", "..", "not-a-directory", "backups")
	c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: backupDir})
	_, err := c.saveFlowSnapshot(RawFlow(`[]`))
	if err == nil {
		t.Fatal("expected snapshot failure")
	}
	if strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "not-a-directory") {
		t.Errorf("backup error did not redact absolute path to basename: %v", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Errorf("backup error classification lost *os.PathError: %T %v", err, err)
	}

	previousLogger := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previousLogger)
	pruneBackups(file, 1, "", "")
	if strings.Contains(logs.String(), root) || !strings.Contains(logs.String(), "not-a-directory") {
		t.Errorf("backup log did not redact absolute path to basename: %s", logs.String())
	}
}

func TestPruneBackupsLargeKeepAllocatesByDirectorySize(t *testing.T) {
	dir := t.TempDir()
	name := "flows-20261130-120000.000000000-000001.json"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pruneBackups(dir, 1_000_000, "", name)
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("one backup with large keep allocated %d bytes; want allocation proportional to entries", allocated)
	}
	if contents, err := os.ReadFile(path); err != nil || string(contents) != "snapshot" {
		t.Fatalf("large keep removed the existing snapshot: %q, %v", contents, err)
	}
}

func TestSnapshotFlows_ZeroKeepDisablesRetention(t *testing.T) {
	const total = 10

	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")

	srv := changingFlowsServer(t)

	// BackupKeep=-1 is the opt-out sentinel (NODERED_BACKUP_KEEP=0 from config).
	c, _ := NewClient(Options{BaseURL: srv.URL, BackupDir: backupDir, BackupKeep: -1})
	ctx := context.Background()

	for i := 0; i < total; i++ {
		if _, err := c.snapshotFlows(ctx); err != nil {
			t.Fatalf("snapshotFlows %d: %v", i, err)
		}
	}

	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, e := range entries {
		if !e.IsDir() {
			count++
		}
	}
	if count != total {
		t.Errorf("expected all %d backup files with keep disabled, got %d", total, count)
	}
}

// changingFlowsServer answers every GET with a different configuration: a
// snapshot identical to the newest one is not written again.
func changingFlowsServer(t *testing.T) *httptest.Server {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"id":"tab%d","type":"tab"}]`, n.Add(1))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSaveFlowSnapshot_ReusesTheNewestWhenNothingChanged(t *testing.T) {
	const a, b = `[{"id":"a","type":"tab"}]`, `[{"id":"b","type":"tab"}]`
	cases := []struct {
		name  string
		saved []string
		want  int
	}{
		{"same", []string{a, a, a}, 1},
		{"same flows in the other API shape", []string{a, `{"flows":` + a + `,"rev":"1"}`, `{"flows":` + a + `,"rev":"2"}`}, 1},
		{"back to an older configuration", []string{a, b, a}, 3},
		{"other node order", []string{`[{"id":"a"},{"id":"b"}]`, `[{"id":"b"},{"id":"a"}]`}, 2},
		{"empty configuration", []string{`[]`, `[]`, a}, 2},
		{"not a configuration", []string{`{}`, `{}`}, 2},
		{"damaged newest file", []string{`[{"id":"a","ty`, a}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := NewClient(Options{BaseURL: "http://x", BackupDir: t.TempDir()})
			for _, raw := range tc.saved {
				path, err := c.saveFlowSnapshot(RawFlow(raw))
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("the returned snapshot does not exist: %v", err)
				}
				if want := FlowArray(RawFlow(raw)); !equalContextFlows(FlowArray(data), want) {
					t.Errorf("the returned snapshot holds %s, want %s", data, raw)
				}
			}
			backups, err := c.ListBackups()
			if err != nil || len(backups) != tc.want {
				t.Errorf("backups = %d, want %d (err=%v)", len(backups), tc.want, err)
			}
		})
	}
}
