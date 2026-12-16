package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setupClaudeCode makes Claude Code the only client, with entry registered
// as "nodered" in an isolated config. A nil entry leaves the config missing.
func setupClaudeCode(t *testing.T, entry map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	oldDetect := detectClients
	t.Cleanup(func() { detectClients = oldDetect })
	detectClients = func(bool) []mcpClient { return []mcpClient{clientByKey("claude-code")} }
	path := filepath.Join(dir, ".claude.json")
	if entry != nil {
		data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"nodered": entry}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// Rerunning init after an update used to print a `claude mcp add` that Claude
// Code rejects with "already exists", and to exit 1 with --write.
func TestRunInit_ClaudeCodeAlreadyConfigured(t *testing.T) {
	path := setupClaudeCode(t, map[string]any{
		"type": "stdio", "command": executablePath(), "args": []string{},
		"env": map[string]string{"NODERED_URL": "http://localhost:1880/", "NODERED_BACKUP_DIR": "/srv/backups"},
	})
	before, _ := os.ReadFile(path)
	for _, args := range [][]string{nil, {"--write"}, {"--dry-run"}} {
		out, stderr, err := runInitOutput(t, "\n\n\n", args...)
		if err != nil || out != "" {
			t.Errorf("%v: out = %q, err = %v; want success and no command", args, out, err)
		}
		if !strings.Contains(stderr, "already configured") || !strings.Contains(stderr, "restart") {
			t.Errorf("%v: stderr must say it is configured and to restart: %q", args, stderr)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("init changed Claude Code's config")
	}
}

func TestRunInit_ClaudeCodeDifferentEntry(t *testing.T) {
	setupClaudeCode(t, map[string]any{
		"command": "docker", "args": []string{"run", "-e", "NODERED_TOKEN=arg-secret"},
		"env": map[string]string{
			"NODERED_URL":        "http://admin:url-secret@old.lan:1880",
			"NODERED_BACKUP_DIR": "/srv/backups",
			"NODERED_PASSWORD":   "env-secret",
		},
	})
	want := "claude mcp remove -s user nodered\n" +
		"claude mcp add -s user nodered -e 'NODERED_URL=http://new.lan:1880' -e 'NODERED_BACKUP_DIR=/srv/backups' -- " +
		shellQuote(executablePath()) + "\n"
	for _, args := range [][]string{nil, {"--write"}, {"--dry-run"}} {
		out, stderr, err := runInitOutput(t, "http://new.lan:1880\ntyped-secret\n\n", args...)
		if out != want {
			t.Errorf("%v: out = %q, want %q", args, out, want)
		}
		write := len(args) == 1 && args[0] == "--write"
		if write != (err != nil) {
			t.Errorf("%v: err = %v; only --write must report that nothing was applied", args, err)
		}
		for _, text := range []string{"command: docker (with arguments)", "old.lan:1880 → http://new.lan:1880", "drops NODERED_PASSWORD", "NODERED_TOKEN was omitted"} {
			if !strings.Contains(stderr, text) {
				t.Errorf("%v: stderr missing %q: %q", args, text, stderr)
			}
		}
		if strings.Contains(out+stderr, "-secret") {
			t.Errorf("%v: output leaked a secret: %q %q", args, out, stderr)
		}
	}
}

// Without a usable entry, init keeps printing the plain add command.
func TestRunInit_ClaudeCodeNoUsableEntry(t *testing.T) {
	for label, content := range map[string]string{
		"missing file": "", "invalid JSON": "{", "other server": `{"mcpServers":{"other":{"command":"x"}}}`,
		"unexpected shape": `{"mcpServers":{"nodered":"x"}}`,
	} {
		t.Run(label, func(t *testing.T) {
			path := setupClaudeCode(t, nil)
			if content != "" {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, stderr, err := runInitOutput(t, "\n\n\n", "--write")
			if !strings.HasPrefix(out, "claude mcp add -s user nodered ") {
				t.Errorf("out = %q, want the add command", out)
			}
			if err == nil || !strings.Contains(stderr, "One step left: run the command above") {
				t.Errorf("err = %v, stderr = %q; want the pending step and an error", err, stderr)
			}
		})
	}
}

func TestSameExecutable(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if !sameExecutable(self, self) {
		t.Error("identical paths must match")
	}
	if sameExecutable("nodered-mcp", self) {
		t.Error("a bare name that is not on PATH must not match")
	}
	if sameExecutable("", self) {
		t.Error("a remote server has no matching command")
	}
}
