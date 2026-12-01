package nodered

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// defaultBackupKeep is the default rolling retention window.
const defaultBackupKeep = 50

// snapshotFlows fetches the full current flow config and writes it to a
// timestamped file under the configured backup directory, BEFORE the write
// that changes the flow configuration. set_flows_state snapshots it too,
// although it starts or stops the runtime rather than changing the flows.
// The palette operations and inject_node take no snapshot: they change the
// installed modules or fire a message, not the flow configuration. This
// protects flow structure only, not the separate encrypted credential store
// or the keys/configuration needed to decrypt it.
//
// It is fail-closed: if the snapshot cannot be written (unreachable Node-RED,
// unwritable dir), the caller aborts the write rather than risk an
// unrecoverable change. Returns the path of the backup file on success.
func (c *Client) snapshotFlows(ctx context.Context) (string, error) {
	raw, err := c.ListFlows(ctx)
	if err != nil {
		return "", fmt.Errorf("backup: fetching current flows: %w", err)
	}

	return c.saveFlowSnapshot(raw)
}

// saveFlowSnapshot persists an already-fetched configuration. Revision-aware
// deployments use it so the backup and deployed base cannot come from different reads.
func (c *Client) saveFlowSnapshot(raw RawFlow) (string, error) {
	c.backupMu.Lock()
	defer c.backupMu.Unlock()

	dir := c.backupsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("backup: creating dir %q: %w", filepath.Base(dir), backupPathError(dir, err))
	}

	// The fixed-width epoch-nanosecond serial stays distinguishable across
	// processes; exclusive creation increments it only when a timestamp ties.
	now := time.Now().UTC()
	stamp := now.Format("20060102-150405.000000000")
	file, name, err := openSnapshotFile(dir, stamp, now.UnixNano())
	if err != nil {
		return "", fmt.Errorf("backup: writing %q: %w", name, backupPathError(filepath.Join(dir, name), err))
	}
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("backup: writing %q: %w", name, backupPathError(filepath.Join(dir, name), err))
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("backup: writing %q: %w", name, backupPathError(filepath.Join(dir, name), err))
	}

	path := filepath.Join(dir, name)
	slog.Info("flows backup written", "file", name, "bytes", len(raw))
	if c.sessionBackup == "" {
		c.sessionBackup = name
	}
	if c.backupKeep > 0 {
		pruneBackups(dir, c.backupKeep, c.sessionBackup, name)
	}
	return path, nil
}

func openSnapshotFile(dir, stamp string, serial int64) (*os.File, string, error) {
	for {
		name := fmt.Sprintf("flows-%s-%019d.json", stamp, serial)
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			serial++
			continue
		}
		return file, name, err
	}
}

// backupPathError keeps filesystem error classification while hiding its path.
type redactedBackupPathError struct {
	path string
	err  error
}

func (e redactedBackupPathError) Error() string {
	var pathErr *os.PathError
	if errors.As(e.err, &pathErr) {
		return fmt.Sprintf("%s %q: %s", pathErr.Op, filepath.Base(pathErr.Path), pathErr.Err)
	}
	message := e.err.Error()
	for path := e.path; path != "." && path != filepath.Dir(path); path = filepath.Dir(path) {
		message = strings.ReplaceAll(message, path, filepath.Base(path))
	}
	for path := filepath.Clean(e.path); path != "." && path != filepath.Dir(path); path = filepath.Dir(path) {
		message = strings.ReplaceAll(message, path, filepath.Base(path))
	}
	return message
}

func (e redactedBackupPathError) Unwrap() error { return e.err }

func backupPathError(path string, err error) error {
	return redactedBackupPathError{path: path, err: err}
}

// pruneBackups keeps the rolling window, the session's first snapshot, and this write.
// Filenames are sorted descending because their fixed-width timestamps encode
// chronology. Deletion errors are logged but do not block writes.
func pruneBackups(dir string, keep int, preserve, newest string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Warn("backup prune: reading dir failed", "dir", filepath.Base(dir), "error", backupPathError(dir, err))
		return
	}

	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "flows-") && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	// Sort descending: newest first (timestamp encoded in name, fixed width).
	sort.Sort(sort.Reverse(sort.StringSlice(names)))

	deleted, kept := 0, 0
	for i, name := range names {
		if i < keep || name == preserve || name == newest {
			kept++
			continue
		}
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil {
			slog.Warn("backup prune: removing file failed", "file", name, "error", backupPathError(path, err))
			kept++
		} else {
			deleted++
		}
	}
	if deleted > 0 {
		slog.Info("backup prune: deleted old backups", "deleted", deleted, "kept", kept)
	}
}

// BackupInfo describes one saved flow snapshot.
type BackupInfo struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modified"`
}

// backupsDir returns the configured backup directory, defaulting to "backups".
func (c *Client) backupsDir() string {
	if c.backupDir == "" {
		return "backups"
	}
	return c.backupDir
}

// ListBackups returns the saved flow snapshots, newest first. The fixed-width
// timestamp makes a descending name sort a reliable chronological order.
// Returns an empty slice if no backups exist yet.
func (c *Client) ListBackups() ([]BackupInfo, error) {
	entries, err := os.ReadDir(c.backupsDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading backup dir %q: %w", filepath.Base(c.backupsDir()), backupPathError(c.backupsDir(), err))
	}

	var out []BackupInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "flows-") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, BackupInfo{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out, nil
}

// ReadBackup returns the raw contents of a saved snapshot by its bare filename.
//
// name must be a bare filename (as returned by ListBackups): any path
// separator or ".." is rejected so a caller — including an LLM — cannot read
// arbitrary files off disk via path traversal.
func (c *Client) ReadBackup(name string) (RawFlow, error) {
	if name == "" {
		return nil, errors.New("backup name is required")
	}
	if name == ".." || strings.ContainsAny(name, `/\`) {
		return nil, errors.New("backup name must be a bare filename, not a path")
	}
	data, err := os.ReadFile(filepath.Join(c.backupsDir(), name))
	if err != nil {
		return nil, fmt.Errorf("reading backup %q: %w", name, backupPathError(filepath.Join(c.backupsDir(), name), err))
	}
	return data, nil
}
