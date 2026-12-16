package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const defaultNodeRedURL = "http://localhost:1880"

// claudeCodeEntry is the part of a Claude Code server entry init compares.
type claudeCodeEntry struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// claudeCodeConfigPath is where `claude mcp add -s user` stores its entries.
func claudeCodeConfigPath() string {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		dir, _ = os.UserHomeDir()
	}
	return filepath.Join(dir, ".claude.json")
}

// findClaudeCodeEntry looks up name among the user-scoped servers. It only
// improves the feedback, so a config it cannot read counts as "not found".
func findClaudeCodeEntry(path, name string) (claudeCodeEntry, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return claudeCodeEntry{}, false
	}
	var root struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return claudeCodeEntry{}, false
	}
	raw, ok := root.Servers[name]
	if !ok {
		return claudeCodeEntry{}, false
	}
	var entry claudeCodeEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return claudeCodeEntry{}, false
	}
	return entry, true
}

// reportExistingClaudeCode handles a name Claude Code already has, where
// `claude mcp add` would fail with "already exists". An entry that matches the
// answers needs no command; a different one needs `claude mcp remove` first.
func reportExistingClaudeCode(entry claudeCodeEntry, name, bin string, env map[string]string, write bool) error {
	if _, ok := env["NODERED_TOKEN"]; ok {
		defer printTokenOmittedNote()
	}
	// Enter at the backup prompt means "no preference": keep the current one.
	env = envWithoutToken(env)
	if dir := entry.Env["NODERED_BACKUP_DIR"]; dir != "" && env["NODERED_BACKUP_DIR"] == "" {
		env["NODERED_BACKUP_DIR"] = dir
	}

	changes := claudeCodeChanges(entry, bin, env)
	if len(changes) == 0 {
		fmt.Fprintf(os.Stderr, "\n✓ %q is already configured in Claude Code with these settings. Nothing to change.\n", name)
		fmt.Fprintf(os.Stderr, "  If you just updated, restart your open Claude Code sessions to load %s.\n", resolveVersion())
		return nil
	}

	fmt.Fprintf(os.Stderr, "\n%q is already configured in Claude Code, with different settings:\n", name)
	for _, change := range changes {
		fmt.Fprintf(os.Stderr, "  %s\n", change)
	}
	fmt.Fprintln(os.Stderr, "\nTo keep the current entry, do nothing.")
	fmt.Fprintln(os.Stderr, "To replace it, run these two commands and restart Claude Code:")
	fmt.Println("claude mcp remove -s user " + name)
	fmt.Println(renderConfig("claude-code", name, bin, env))
	if dropped := envOnlyInEntry(entry, env); len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "\nReplacing it also drops %s. To keep them, copy their values first: claude mcp get %s\n", strings.Join(dropped, ", "), name)
	}
	if write {
		return fmt.Errorf("configuration was not applied: Claude Code already has a different %q entry", name)
	}
	return nil
}

// claudeCodeChanges describes what replacing entry would change. It never
// prints arguments or URL passwords, which may hold secrets.
func claudeCodeChanges(entry claudeCodeEntry, bin string, env map[string]string) []string {
	var changes []string
	if len(entry.Args) > 0 || !sameExecutable(entry.Command, bin) {
		current := entry.Command
		if current == "" {
			current = "(none, remote server)"
		} else if len(entry.Args) > 0 {
			current += " (with arguments)"
		}
		changes = append(changes, fmt.Sprintf("command: %s → %s", current, bin))
	}
	currentURL := entry.Env["NODERED_URL"]
	if currentURL == "" {
		currentURL = defaultNodeRedURL
	}
	if strings.TrimRight(currentURL, "/") != strings.TrimRight(env["NODERED_URL"], "/") {
		changes = append(changes, fmt.Sprintf("NODERED_URL: %s → %s", redactURL(currentURL), redactURL(env["NODERED_URL"])))
	}
	if current, next := entry.Env["NODERED_BACKUP_DIR"], env["NODERED_BACKUP_DIR"]; current != next {
		if current == "" {
			current = "(default)"
		}
		changes = append(changes, fmt.Sprintf("NODERED_BACKUP_DIR: %s → %s", current, next))
	}
	return changes
}

// sameExecutable also accepts the bare command name the docs use for manual
// setup: it follows PATH, so it already runs the updated binary.
func sameExecutable(current, bin string) bool {
	if current == bin {
		return true
	}
	resolved, err := exec.LookPath(current)
	if err != nil {
		return false
	}
	if current == "nodered-mcp" {
		return true
	}
	a, errA := os.Stat(resolved)
	b, errB := os.Stat(bin)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable URL)"
	}
	return u.Redacted()
}

// envOnlyInEntry lists the names, never the values, of the variables that the
// replacement command would lose.
func envOnlyInEntry(entry claudeCodeEntry, env map[string]string) []string {
	var names []string
	for key := range entry.Env {
		if _, ok := env[key]; !ok {
			names = append(names, key)
		}
	}
	sort.Strings(names)
	return names
}
