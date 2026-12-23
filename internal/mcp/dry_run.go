package mcp

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/fgjcarlos/nodered-mcp/internal/nodered"
)

// dryRunArg is the optional argument of the write tools that can report what
// they would change instead of changing it (issues #524 and #532).
const dryRunArg = "dry_run"

func withDryRun() mcp.ToolOption {
	return mcp.WithBoolean(dryRunArg,
		mcp.Description("Preview the change in the format of diff_flows, with the checks and errors of the real write, without deploying or saving a backup. Default false."))
}

// withDryRunPolicy routes a dry run past the policy for writes: it only reads,
// so it is retried and bounded like a read, and a failure is never reported as
// an action that may have been executed.
//
// It also refuses a dry_run that would not be honored, because the tool has no
// such argument or the value is not a boolean. Ignoring it would change the
// runtime of someone who asked for the opposite.
func (s *Server) withDryRunPolicy(tool mcp.Tool, handler server.ToolHandlerFunc) server.ToolHandlerFunc {
	write := s.withTimeoutAttempts(tool.Name, handler, 1)
	preview := s.withTimeoutRetry(tool.Name, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return handler(nodered.WithDryRun(ctx), req) // a fresh one for each attempt
	})
	_, supported := tool.InputSchema.Properties[dryRunArg]
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req.GetArguments()[dryRunArg] == nil {
			return write(ctx, req)
		}
		dryRun, err := req.RequireBool(dryRunArg)
		if err != nil {
			return mcp.NewToolResultError(err.Error() + "; nothing was changed"), nil
		}
		if !dryRun {
			return write(ctx, req)
		}
		if !supported {
			return mcp.NewToolResultError(fmt.Sprintf("%s has no %s argument; nothing was changed", tool.Name, dryRunArg)), nil
		}
		ctx, cancel := context.WithTimeout(ctx, toolTimeout)
		defer cancel()
		return preview(ctx, req)
	}
}

// writeResult is the answer of a write that succeeded: message, or the
// difference it would make when ctx is a dry run. dryRunNotes go after it.
func writeResult(ctx context.Context, message, dryRunNotes string) (*mcp.CallToolResult, error) {
	diff, dry := nodered.DryRunDiff(ctx)
	if !dry {
		return mcp.NewToolResultText(message), nil
	}
	const done = "Dry run: nothing was deployed and no backup was taken. "
	if diff.Empty() {
		return mcp.NewToolResultText(done + "This write would not change the live configuration." + dryRunNotes), nil
	}
	summary := fmt.Sprintf("This write would make %d difference(s) in the live configuration: %d added, %d removed, %d changed. "+
		"If the configuration changes before the real write, the result can be different.",
		diff.Total(), len(diff.Added), len(diff.Removed), len(diff.Changed))
	out, err := renderDiff(diff)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("encoding diff: %v", err)), nil
	}
	return mcp.NewToolResultText(done + summary + out + dryRunNotes), nil
}

// dryRunForceNotice says that force skipped the reference checks here too.
func dryRunForceNotice(force bool) string {
	if !force {
		return ""
	}
	return "\n\nThe references were NOT validated, as force=true asked."
}
