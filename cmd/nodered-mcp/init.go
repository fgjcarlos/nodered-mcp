package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

type mcpClient struct {
	key, name string
	commands  []string // CLI executables that establish installation evidence.
	probes    []string // Explicit config files or platform application markers.
	note      string
	format    string // Non-standard renderer; empty uses the rootKey JSON shape.
	writePath string // Empty when safe automatic merging is unsupported.
	rootKey   string
	example   string
}

func knownClients() []mcpClient {
	home, _ := os.UserHomeDir()
	cfg, _ := os.UserConfigDir()
	return clientCatalog(runtime.GOOS, home, cfg, os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA"), os.Getenv("PI_CODING_AGENT_DIR"))
}

func clientCatalog(goos, home, cfg, appData, localAppData, piAgentDir string) []mcpClient {
	// Pi reads <agent-dir>/mcp.json; PI_CODING_AGENT_DIR overrides ~/.pi/agent.
	if piAgentDir == "" {
		piAgentDir = filepath.Join(home, ".pi", "agent")
	}
	claudeDesktopConfig := filepath.Join(cfg, "Claude", "claude_desktop_config.json")
	if goos == "windows" && appData != "" {
		claudeDesktopConfig = filepath.Join(appData, "Claude", "claude_desktop_config.json")
	}
	claudeDesktop := []string{claudeDesktopConfig}
	cursor := []string{filepath.Join(home, ".cursor", "mcp.json")}
	var vscode []string
	if goos == "windows" {
		claudeDesktop = append(claudeDesktop, filepath.Join(localAppData, "Programs", "Claude", "Claude.exe"))
		cursor = append(cursor, filepath.Join(localAppData, "Programs", "Cursor", "Cursor.exe"))
		vscode = []string{
			filepath.Join(appData, "Code", "User", "mcp.json"),
			filepath.Join(localAppData, "Programs", "Microsoft VS Code", "Code.exe"),
		}
	} else if goos == "darwin" {
		claudeDesktop = append(claudeDesktop, "/Applications/Claude.app", filepath.Join(home, "Applications", "Claude.app"))
		cursor = append(cursor, "/Applications/Cursor.app", filepath.Join(home, "Applications", "Cursor.app"))
		vscode = append(vscode, "/Applications/Visual Studio Code.app", filepath.Join(home, "Applications", "Visual Studio Code.app"))
	} else {
		vscode = append(vscode,
			filepath.Join(cfg, "Code", "User", "mcp.json"),
			"/usr/share/applications/code.desktop",
			filepath.Join(home, ".local", "share", "applications", "code.desktop"),
		)
		claudeDesktop = append(claudeDesktop, "/usr/share/applications/claude-desktop.desktop", filepath.Join(home, ".local", "share", "applications", "claude-desktop.desktop"))
		cursor = append(cursor, "/usr/share/applications/cursor.desktop", filepath.Join(home, ".local", "share", "applications", "cursor.desktop"))
	}

	return []mcpClient{
		{
			key: "claude-desktop", name: "Claude Desktop", probes: claudeDesktop,
			note:      "paste into " + claudeDesktopConfig,
			writePath: claudeDesktopConfig, rootKey: "mcpServers",
			example: "examples/claude_desktop_config.json",
		},
		{key: "claude-code", name: "Claude Code", commands: []string{"claude"}, note: "run the command below", format: "claude-code"},
		{
			key: "cursor", name: "Cursor", commands: []string{"cursor"}, probes: cursor,
			note:      "paste into .cursor/mcp.json (workspace) or ~/.cursor/mcp.json (global)",
			writePath: filepath.Join(home, ".cursor", "mcp.json"),
			rootKey:   "mcpServers", example: "examples/cursor_mcp.json",
		},
		{
			key: "vscode", name: "VS Code", commands: []string{"code"}, probes: vscode,
			note: "paste into .vscode/mcp.json", rootKey: "servers",
			example: "examples/vscode_mcp.json",
		},
		{
			key: "gemini", name: "Gemini CLI", commands: []string{"gemini"},
			note:      "paste into " + filepath.Join(home, ".gemini", "settings.json"),
			writePath: filepath.Join(home, ".gemini", "settings.json"),
			rootKey:   "mcpServers", example: "examples/gemini_settings.json",
		},
		{
			key: "opencode", name: "OpenCode", commands: []string{"opencode"},
			note:   "paste into " + filepath.Join(cfg, "opencode", "opencode.json"),
			format: "opencode", rootKey: "mcp", example: "examples/opencode_config.json",
		},
		{
			key: "pi", name: "Pi", commands: []string{"pi"},
			note:   "paste into " + filepath.Join(piAgentDir, "mcp.json"),
			format: "pi", rootKey: "mcpServers", example: "examples/pi_mcp_config.json",
		},
	}
}

var detectClients = detectClientsImpl

func detectClientsImpl(all bool) []mcpClient {
	var out []mcpClient
	for _, c := range knownClients() {
		if all || clientInstalled(c) {
			out = append(out, c)
		}
	}
	return out
}

func clientInstalled(c mcpClient) bool {
	for _, command := range c.commands {
		if _, err := exec.LookPath(command); err == nil {
			return true
		}
	}
	for _, path := range c.probes {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	return false
}

const defaultServerName = "nodered"

// A leading dash would make the name look like a Claude Code CLI option.
var initServerName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	all := fs.Bool("all", false, "show every known client, not just detected ones")
	name := fs.String("name", defaultServerName, "MCP server entry name (letters, digits, underscores, and hyphens; no leading hyphen)")
	write := fs.Bool("write", false, "write config without a token (configure NODERED_TOKEN outside the file)")
	// --dry-run is a SIBLING of --write, not a mode of it: it previews the
	// exact merged config in memory and prints it, then stops. Combining
	// the two is contradictory (preview vs. commit) and is rejected below
	// so callers can detect the misuse rather than have one flag silently
	// shadow the other.
	dryRun := fs.Bool("dry-run", false, "preview the --write merge without writing files; with --all, show a manual snippet for clients without a writable config target")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if *write && *dryRun {
		return fmt.Errorf("--write and --dry-run are mutually exclusive: --dry-run prints the merge without applying it, --write applies it")
	}
	if !initServerName.MatchString(*name) {
		return fmt.Errorf("invalid --name %q: use ASCII letters, digits, underscores, or hyphens (no leading hyphen)", *name)
	}
	explicitName := false
	fs.Visit(func(f *flag.Flag) { explicitName = explicitName || f.Name == "name" })

	clients := detectClients(*all)
	if len(clients) == 0 {
		return fmt.Errorf("no supported MCP client detected; install one or rerun with --all to generate a config manually")
	}

	bin := executablePath()
	in := bufio.NewScanner(os.Stdin)
	url := ask(in, "Node-RED URL", defaultNodeRedURL)
	token := ask(in, "Node-RED token (optional, Enter to skip)", "")
	backupDir := ask(in, "Backup directory", "backups")
	if *name != defaultServerName && backupDir == "backups" {
		fmt.Fprintf(os.Stderr, "# For %q, use a distinct absolute backup directory to keep instances' backups separate.\n", *name)
	}

	target := chooseClient(in, clients)
	env := buildEnv(url, token, backupDir)

	if target.key == "claude-code" {
		if entry, ok := findClaudeCodeEntry(claudeCodeConfigPath(), *name); ok {
			return reportExistingClaudeCode(entry, *name, bin, env, *write)
		}
	}

	switch {
	case *dryRun:
		return runInitDryRun(target, *name, bin, env, explicitName, *all)
	case *write:
		var confirmOverwrite func() bool
		if explicitName {
			confirmOverwrite = func() bool {
				answer := ask(in, fmt.Sprintf("Overwrite existing server %q? Type yes to confirm", *name), "no")
				return strings.EqualFold(answer, "yes")
			}
		}
		return writeClientConfig(target, *name, bin, env, confirmOverwrite)
	}

	fmt.Fprintf(os.Stderr, "\n--- %s: %s ---\n", target.name, target.note)
	fmt.Println(renderConfig(target.key, *name, bin, env))
	if token != "" {
		printTokenOmittedNote()
	}
	return nil
}

// runInitDryRun previews the merge --write would commit for target,
// without ever calling writeJSONObject. For clients with no safe write
// target, it prints the manual snippet (as --write does) and returns an
// error unless the client was selected with --all.
//
// The preview is the merged config with secret-bearing values masked, so
// it is NOT byte-identical to the file --write produces when the existing
// config already holds a value under a secret-bearing key: the preview
// shows REDACTED where the file keeps the real value. The same entries
// are merged, even when --write would first require confirmation.
func runInitDryRun(target mcpClient, name, bin string, env map[string]string, explicitName, all bool) error {
	path, rootKey, ok := writableTarget(target.key)
	if !ok {
		fmt.Fprintf(os.Stderr, "\n--- %s: %s ---\n", target.name, target.note)
		fmt.Println(renderConfig(target.key, name, bin, env))
		if _, ok := env["NODERED_TOKEN"]; ok {
			printTokenOmittedNote()
		}
		if all {
			fmt.Fprintf(os.Stderr, "\n# dry-run: no merge preview for %s; showing the manual setup snippet instead.\n", target.name)
			return nil
		}
		fmt.Fprintf(os.Stderr, "\n(--dry-run isn't supported for %s — the merge preview requires a writable config target)\n", target.name)
		return fmt.Errorf("--dry-run is not supported for %s: no preview was produced", target.name)
	}
	var data []byte
	if existing, err := os.ReadFile(path); err == nil {
		data = existing
	} else if !os.IsNotExist(err) {
		return err
	}
	root, replacing, err := mergeServer(data, path, rootKey, name, bin, env)
	if err != nil {
		return err
	}
	if replacing && explicitName {
		fmt.Fprintf(os.Stderr, "\n# Replacing existing server %q with --write requires confirmation.\n", name)
	}
	preview, err := marshalIndentedJSON(redactSecrets(root))
	if err != nil {
		return err
	}
	fmt.Println(strings.TrimSuffix(string(preview), "\n"))
	fmt.Fprintf(os.Stderr, "\n# dry-run: no file, directory, backup, or temp file was created or modified.\n")
	return nil
}

// executablePath returns the path to write into the generated MCP config.
// Keep the invoked symlink path when available; os.Executable resolves it on
// Linux and would otherwise store a version-specific package-manager target.
// If the invocation name cannot be resolved, use the stable command name, which
// requires nodered-mcp to be on the client's PATH.
func executablePath() string {
	bin, err := os.Executable()
	if err != nil || bin == "" {
		bin = "nodered-mcp"
	}
	return executablePathFor(os.Args[0], bin)
}

func executablePathFor(invoked, fallback string) string {
	if invoked == "" {
		return fallback
	}
	path := invoked
	if filepath.Base(path) == path {
		var err error
		path, err = exec.LookPath(path)
		if err != nil {
			return "nodered-mcp"
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return fallback
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return path
	}
	return fallback
}

// writeClientConfig merges the named server when the config target is known.
// For clients without a safe write target, it prints the manual snippet.
func writeClientConfig(c mcpClient, name, bin string, env map[string]string, confirmOverwrite func() bool) error {
	path, rootKey, ok := writableTarget(c.key)
	if !ok {
		fmt.Fprintf(os.Stderr, "\n--- %s: %s ---\n", c.name, c.note)
		fmt.Println(renderConfig(c.key, name, bin, env))
		if _, ok := env["NODERED_TOKEN"]; ok {
			printTokenOmittedNote()
		}
		step := "paste the snippet above into its config"
		if c.key == "claude-code" {
			step = "run the command above"
		}
		fmt.Fprintf(os.Stderr, "\nOne step left: %s, then restart %s.\n", step, c.name)
		return fmt.Errorf("configuration was not applied: --write cannot edit the %s config", c.name)
	}
	if err := mergeServerIntoFile(path, rootKey, name, bin, env, confirmOverwrite); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "✓ wrote '%s' server to %s\n", name, path)
	if _, ok := env["NODERED_TOKEN"]; ok {
		printTokenOmittedNote()
	}
	fmt.Fprintln(os.Stderr, "  (previous file saved as .bak) — restart the client to load it.")
	return nil
}

func printTokenOmittedNote() {
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "# NODERED_TOKEN was omitted to avoid persisting a secret.")
	fmt.Fprintln(os.Stderr, "# Set it in the environment, OS keychain, or secret manager before starting the client.")
}

// writableTarget uses the catalog's safe global write target, if one exists.
func writableTarget(key string) (path, rootKey string, ok bool) {
	for _, client := range knownClients() {
		if client.key == key && client.writePath != "" {
			return client.writePath, client.rootKey, true
		}
	}
	return "", "", false
}

// mergeServer is the pure half of mergeServerIntoFile: it parses the
// existing JSON (or starts from empty for a missing/blank file), rejects a
// non-object rootKey collection, and returns the merged root and whether the
// selected entry already existed. path labels errors; it may be empty.
func mergeServer(data []byte, path, rootKey, name, bin string, env map[string]string) (map[string]any, bool, error) {
	root, err := parseJSONObject(data, path)
	if err != nil {
		return nil, false, err
	}
	var servers map[string]any
	value, exists := root[rootKey]
	if !exists {
		servers = map[string]any{}
	} else {
		var ok bool
		servers, ok = value.(map[string]any)
		if !ok {
			if path == "" {
				return nil, false, fmt.Errorf("existing config has non-object %q; refusing to overwrite it", rootKey)
			}
			return nil, false, fmt.Errorf("existing config at %s has non-object %q; refusing to overwrite it", path, rootKey)
		}
	}
	_, replacing := servers[name]
	servers[name] = map[string]any{"command": bin, "env": envWithoutToken(env)}
	root[rootKey] = servers
	return root, replacing, nil
}

// mergeServerIntoFile changes only the named entry and backs up the previous
// config. A nil confirmOverwrite preserves the implicit name's legacy behavior.
func mergeServerIntoFile(path, rootKey, name, bin string, env map[string]string, confirmOverwrite func() bool) error {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	root, replacing, err := mergeServer(data, path, rootKey, name, bin, env)
	if err != nil {
		return err
	}
	if replacing && confirmOverwrite != nil {
		if !confirmOverwrite() {
			return fmt.Errorf("refusing to overwrite existing server %q without confirmation", name)
		}
		// Don't apply a stale merge if the client saved changes during the prompt.
		current, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("re-read config after overwrite confirmation: %w", err)
		}
		if !bytes.Equal(current, data) {
			return fmt.Errorf("config changed while waiting for confirmation; rerun init")
		}
	}
	return writeJSONObject(path, root)
}

// parseJSONObject is readJSONObject's file-IO-free half: it returns an
// empty map for missing-or-blank input, an error for non-empty invalid
// JSON, and a usable map otherwise. Used by mergeServer so --dry-run
// never has to touch the filesystem.
//
// path is only used to label the error; pass "" when there is no file
// behind the bytes (the --dry-run preview of a file that may not exist).
func parseJSONObject(data []byte, path string) (map[string]any, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		if path == "" {
			return nil, fmt.Errorf("existing config is not valid JSON — refusing to overwrite it: %w", err)
		}
		return nil, fmt.Errorf("existing config at %s is not valid JSON — refusing to overwrite it: %w", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// secretKeys is the set of exact env-var key names whose values are
// considered secret-bearing for the --dry-run preview. ponytail: key-name
// redaction by exact match, not substring; a secret stored under an
// unexpected key (e.g. MY_TOKEN_VALUE) would still appear. Upgrade to an
// explicit per-client opt-in list (config.yaml) when that bites.
var secretKeys = map[string]struct{}{
	"NODERED_TOKEN": {},
	"TOKEN":         {},
	"API_KEY":       {},
	"PASSWORD":      {},
	"SECRET":        {},
}

// redactSecrets walks the merged config and masks values for known
// secret-bearing keys. It is a preview-time transformation only; the
// bytes that --write would commit are produced before this step.
func redactSecrets(root map[string]any) map[string]any {
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, val := range x {
				if _, isSecret := secretKeys[k]; isSecret {
					if str, ok := val.(string); ok && str != "" {
						out[k] = "REDACTED"
						continue
					}
				}
				out[k] = walk(val)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, val := range x {
				out[i] = walk(val)
			}
			return out
		default:
			return v
		}
	}
	out := walk(root)
	return out.(map[string]any)
}

// readJSONObject reads a JSON object, returning an empty map if the file is
// missing or blank. A non-empty file that fails to parse is an error — we do
// NOT overwrite a config we can't understand. Thin file-IO wrapper over
// parseJSONObject so both read paths share one validation.
func readJSONObject(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseJSONObject(data, path)
}

// writeJSONObject writes m as indented JSON, creating parent dirs and backing
// up any existing file to path+".bak" first.
//
// Safety invariants enforced here (issue #70):
//   - The parent directory is created with owner-only permissions.
//   - A failed backup of the existing config is an error: we never
//     silently overwrite the user's config when a backup could not be
//     taken.
//   - The new file is written atomically via atomicWriteFile: a
//     partially-written config cannot replace a valid one if the
//     process is killed mid-write.
//   - The final file is owner-only (0o600).
func writeJSONObject(path string, m map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if data, err := os.ReadFile(path); err == nil {
		if err := atomicWriteFile(path+".bak", data, 0o600); err != nil {
			return fmt.Errorf("backup existing config to %q: %w", path+".bak", err)
		}
	}
	out, err := marshalIndentedJSON(m)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, out, 0o600)
}

// atomicWriteFile writes data to path atomically: it stages a
// sibling temp file in the same directory, fsyncs it, and renames
// it over the target. A failure at any step leaves the original
// file untouched (or removes the staged temp on rename failure).
//
// Same-directory staging guarantees the rename is atomic on the
// same filesystem (POSIX rename(2)). The temp file is created with
// 0o600 so a process death between CreateTemp and rename cannot
// leave a world-readable copy on disk.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(path, perm)
	return nil
}

// ask prints a prompt to stderr and reads one line; empty input keeps def.
// Prompts go to stderr so stdout carries only the snippet (pipe-friendly).
func ask(in *bufio.Scanner, label, def string) string {
	if def != "" {
		fmt.Fprintf(os.Stderr, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(os.Stderr, "%s: ", label)
	}
	if !in.Scan() {
		return def
	}
	if v := strings.TrimSpace(in.Text()); v != "" {
		return v
	}
	return def
}

func chooseClient(in *bufio.Scanner, clients []mcpClient) mcpClient {
	if len(clients) == 1 {
		return clients[0]
	}
	fmt.Fprintln(os.Stderr, "\nDetected MCP clients:")
	for i, c := range clients {
		fmt.Fprintf(os.Stderr, "  %d) %s\n", i+1, c.name)
	}
	for {
		choice := ask(in, "Pick a client (number)", "1")
		if n := parseIndex(choice, len(clients)); n >= 0 {
			return clients[n]
		}
		fmt.Fprintln(os.Stderr, "  invalid choice")
	}
}

// parseIndex turns a 1-based string into a 0-based index, or -1 if invalid.
func parseIndex(s string, n int) int {
	i := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return -1
		}
		i = i*10 + int(r-'0')
	}
	if s == "" || i < 1 || i > n {
		return -1
	}
	return i - 1
}

// buildEnv assembles the env vars for the server, omitting empty/default ones.
func buildEnv(url, token, backupDir string) map[string]string {
	env := map[string]string{"NODERED_URL": url}
	if token != "" {
		env["NODERED_TOKEN"] = token
	}
	if backupDir != "" && backupDir != "backups" {
		env["NODERED_BACKUP_DIR"] = backupDir
	}
	return env
}

func envWithoutToken(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for key, value := range env {
		if key == "NODERED_TOKEN" {
			continue
		}
		out[key] = value
	}
	return out
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func marshalIndentedJSON(value any) ([]byte, error) {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
}

func renderConfig(key, name, bin string, answers map[string]string) string {
	env := envWithoutToken(answers)
	client := clientByKey(key)

	if client.format == "claude-code" {
		var b strings.Builder
		// User scope avoids binding the server to the working directory.
		b.WriteString("claude mcp add -s user " + name)
		for _, k := range []string{"NODERED_URL", "NODERED_TOKEN", "NODERED_BACKUP_DIR"} {
			if v, ok := env[k]; ok {
				fmt.Fprintf(&b, " -e %s", shellQuote(k+"="+v))
			}
		}
		b.WriteString(" -- " + shellQuote(bin))
		return b.String()
	}

	server := map[string]any{"command": bin, "env": env}
	var doc map[string]any
	switch client.format {
	case "opencode":
		doc = map[string]any{
			"$schema": "https://opencode.ai/config.json",
			"mcp": map[string]any{name: map[string]any{
				"type": "local", "command": []string{bin}, "enabled": true, "environment": env,
			}},
		}
	default:
		if client.format == "pi" {
			server["lifecycle"] = "keep-alive"
		}
		rootKey := client.rootKey
		if rootKey == "" {
			rootKey = "mcpServers"
		}
		doc = map[string]any{rootKey: map[string]any{name: server}}
	}
	out, _ := marshalIndentedJSON(doc)
	return strings.TrimSuffix(string(out), "\n")
}

func clientByKey(key string) mcpClient {
	for _, client := range knownClients() {
		if client.key == key {
			return client
		}
	}
	return mcpClient{}
}
