# Issue #458 — backup names and session pruning
Source: https://github.com/fgjcarlos/nodered-mcp/issues/458.

## Specs
- S1: "In errors, show only the file name." "No message contains absolute paths."
- S2: "Suffix with a millisecond timestamp (or a number read from the directory), stable across processes." "Two consecutive processes do not produce names that can be confused."
- S3: "Never prune the first backup of the session, or raise the default and document it in the README." "The pre-session backup survives that session."

## Tasks
- T1 [implemented; independent proof pending] S1–S3 — Implement the backup error/name and session-pruning requirements. Target ~250–350 changed lines for implementation; risk item 1: pruning deletes stored snapshots. Route: writer. Commits: `f4b3769`, `a992d5e`.

## Log
- L1: "Resuelve la issue #458" — https://github.com/fgjcarlos/nodered-mcp/issues/458.
- L2: Implementation slice `f4b3769`: 599 changed lines, including tests/docs; bounded R3-001 correction `a992d5e`: 58 lines (651 cumulative). Native review: high risk, `reviewDue: true` (`high_risk`); lineage `review-782a82a22e5c453b` approved and authority consumed by native acknowledgement. `git diff --check`, `go test ./...`, and `go test -race ./internal/nodered ./internal/mcp -run 'Backup|SnapshotFlows' -count=1` passed. Independent verification remains pending: `GOPROXY=off go list -m -json all` failed because required modules were missing from the offline cache; no live instance or remote publication.
