# Issue #458 — backup names and session pruning
Source: https://github.com/fgjcarlos/nodered-mcp/issues/458.

## Specs
- S1: "In errors, show only the file name." "No message contains absolute paths."
- S2: "Suffix with a millisecond timestamp (or a number read from the directory), stable across processes." "Two consecutive processes do not produce names that can be confused."
- S3: "Never prune the first backup of the session, or raise the default and document it in the README." "The pre-session backup survives that session."

## Tasks
- T1 [pending] S1–S3 — Implement the backup error/name and session-pruning requirements. Target ~250–350 changed lines for implementation; risk item 1: pruning deletes stored snapshots. Route: writer. Commit: pending.

## Log
- L1: "Resuelve la issue #458" — https://github.com/fgjcarlos/nodered-mcp/issues/458.
