package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

const backupRecoveryWarning = "Backups do not include credentials; deleting nodes or tabs can permanently remove them."

// backupRecoveryNotice is sent at initialization and repeated after deletion or restoration.
// The Admin API snapshot cannot recover the runtime's separate secret store.
const backupRecoveryNotice = "WARNING: backups are structural snapshots of /flows only; " +
	"they do not include Node-RED's separate encrypted credential store or its encryption keys/configuration. " +
	"Deleting nodes or tabs can permanently remove their credentials; restore_backup cannot recover those credentials. " +
	"Before deleting or replacing flows, stop Node-RED and take an authorized, consistent external backup of its user directory " +
	"including the matching flow file, encrypted credential store, settings.js and credentialSecret " +
	"(or the generated key in .config.runtime.json and any externally supplied secret). " +
	"For full recovery, stop Node-RED and restore that matching external backup with its original key/configuration, " +
	"then restart; otherwise re-enter credentials in the Node-RED editor and deploy. " +
	"A successful structural restore does not mean authentication was recovered."

// handleListBackups lists saved flow snapshots.
func (s *Server) handleListBackups(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	slog.Debug("tool: list_backups")

	backups, err := s.nrClient.ListBackups()
	if err != nil {
		slog.Error("list_backups failed", "error", err)
		return mcp.NewToolResultError(fmt.Sprintf("reading backups: %v", err)), nil
	}
	if len(backups) == 0 {
		return mcp.NewToolResultText("No backups saved yet."), nil
	}
	out, err := json.MarshalIndent(backups, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding backups: %v", err)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf("```json\n%s\n```", string(out))), nil
}

// handleDiffFlows compares two flow configurations.
func (s *Server) handleDiffFlows(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	from, err := req.RequireString("from")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	to := req.GetString("to", "current")
	slog.Debug("tool: diff_flows")

	before, err := s.resolveFlowSource(ctx, from)
	if err != nil {
		return flowSourceResultError(from, err)
	}
	after, err := s.resolveFlowSource(ctx, to)
	if err != nil {
		return flowSourceResultError(to, err)
	}

	diff := nodered.DiffFlows(before, after)
	if diff.Empty() {
		return mcp.NewToolResultText(fmt.Sprintf("%q and %q are identical.", from, to)), nil
	}
	out, err := json.MarshalIndent(diff, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding diff: %v", err)), nil
	}
	return mcp.NewToolResultText(fmt.Sprintf(
		"%d difference(s) between %q and %q: %d added, %d removed, %d changed.\n\n```json\n%s\n```",
		diff.Total(), from, to, len(diff.Added), len(diff.Removed), len(diff.Changed), string(out),
	)), nil
}

func flowSourceResultError(name string, err error) (*mcp.CallToolResult, error) {
	if name == "" || name == ".." || strings.ContainsAny(name, `/\\`) {
		return toolResultError(err, fmt.Sprintf("reading flow source: %v", err))
	}
	return toolResultError(err, fmt.Sprintf("reading %q: %v", name, err))
}

// resolveFlowSource turns a diff operand into a flow configuration. "current"
// reads the live instance; anything else names a backup, with "latest" meaning
// the most recent one.
func (s *Server) resolveFlowSource(ctx context.Context, name string) (nodered.RawFlow, error) {
	if name == "current" {
		return s.nrClient.ListFlows(ctx)
	}
	if name == "latest" {
		backups, err := s.nrClient.ListBackups()
		if err != nil {
			return nil, err
		}
		if len(backups) == 0 {
			return nil, errors.New("no backups have been saved yet")
		}
		name = backups[0].Name
	}
	return s.nrClient.ReadBackup(name)
}

// handleRestoreBackup restores the full flow config from a saved backup.
func (s *Server) handleRestoreBackup(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("backup")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// Issue #334: a backup is validated as the configuration it would
	// install, and a backup whose references no longer resolve is refused
	// before the runtime is contacted. The force argument is the explicit,
	// documented way to install such a backup anyway — nothing reaches
	// the unchecked path by accident.
	force := req.GetBool("force", false)

	// "latest" resolves to the most recent backup.
	if name == "latest" {
		backups, err := s.nrClient.ListBackups()
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("reading backups: %v", err)), nil
		}
		if len(backups) == 0 {
			return mcp.NewToolResultError("no backups to restore"), nil
		}
		name = backups[0].Name
	}
	slog.Debug("tool: restore_backup")

	// Issue #310: the restore's HTTP work and the helper-pointer
	// invalidation must run under the same lock acquisition that
	// handleSetContext holds across its whole critical section.
	// A restore that took the lock only around the pointer clear
	// would let POST /flows race with an in-flight set_context:
	// the deploy would land while a caller was still using the
	// pre-restore helper.
	//
	// The lock is taken BEFORE the HTTP work and held through the
	// pointer clear so both routes (this one and
	// handleSetContext) obey the same ctxHelperMu -> writeMu
	// ordering inside the nodered.Client. nodered.Client.writeMu
	// does not need to guard the inject — ctxHelperMu held across
	// the inject dispatch in handleSetContext is sufficient.
	//
	// On a failed restore we do NOT clear the helper: the runtime
	// is unchanged, so the existing helper still points at valid
	// runtime state. Clearing it on failure would force a
	// re-provision (4 NR round-trips) for no benefit.
	content, err := s.nrClient.ReadBackup(name)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("reading backup: %v", err)), nil
	}

	// Issue #311: a restore is a full deployment, so it carries the
	// same MCP_NODE_DENYLIST obligation as every other write tool. A
	// backup saved before the policy changed can hold a type that is
	// denied now, and restoring it would reintroduce the exact RCE
	// path #81 closed. The client refuses before the snapshot and
	// before the POST, and names the type so the operator can act.
	if err := s.ctxHelperMu.LockContext(ctx); err != nil {
		return mcp.NewToolResultError("waiting for context helper lock: " + err.Error() + "; no action was started"), nil
	}
	defer s.ctxHelperMu.Unlock()
	restore := s.nrClient.RestoreFlows
	if force {
		restore = s.nrClient.RestoreFlowsUnchecked
	}
	if err := restore(ctx, content); err != nil {
		slog.Error("restore_backup failed", "error", err, "backup", name)
		if t, denied := deniedNodeType(err); denied {
			return mcp.NewToolResultError(deniedBackupMessage(name, t)), nil
		}
		if res, refused := configValidationResult(err,
			"Fix the references and restore again, or pass force=true to install this "+
				"backup without validating its references."); refused {
			return res, nil
		}
		return toolResultError(err, fmt.Sprintf("restoring: %v", err))
	}
	s.ctxHelper = nil
	notice := ""
	if force {
		notice = "\n\nThe backup was restored WITHOUT validating its references, as force=true asked."
	}
	return mcp.NewToolResultText(fmt.Sprintf("Restored flow config from %q (current state was backed up first).", name) + notice + "\n\n" + backupRecoveryNotice), nil
}

// prettyJSON indents raw JSON for display, falling back to the raw bytes if
// it doesn't parse.
