# Issue #459 — Small output fixes (inject_node, get_debug_messages, get_node_status, list_subflows)
Source: https://github.com/fgjcarlos/nodered-mcp/issues/459
Branch: `feat/issue-459-output-fixes` · Status: implemented and committed; push and PR are the human's decision

## Specs

S1. "**`inject_node`:** its `payload` parameter replaces the whole message. Rename it to `msg`, keep `payload` as a deprecated alias or as a shortcut for `msg.payload`, and document it."

S2. "**`get_debug_messages`:** all messages in a batch share `receivedAt`. Use the Node-RED message's own timestamp, or the arrival time of each one."

S3. "**`get_node_status`:** exclude `group`, `comment` and `tab`. When there is no status, show \"no status\" instead of \"unknown\"."

S4. "**`list_subflows`:** disable HTML escaping in JSON serialization (`SetEscapeHTML(false)`) so that `>` does not come out as `\\u003e`."

S5. "One test per item."

## Tasks

- [x] T1 → S1–S5 | writer: `inject_node` `msg` parameter with deprecated `payload` alias, per-message `receivedAt`, `get_node_status` filtering and "no status", unescaped `list_subflows` output, one test per item, docs/help updated | commit: `58bdeb6`

## Log

L1. Resuelve la issue #459

L2. Issue body (source: stress test of 2026-11-26 against a local Node-RED 5.0.9 (`adminAuth` enabled), nodered-mcp v0.10.0, commit `7144e47`). Type: enhancement · Priority: P3. Files named by the issue: `internal/mcp/tools_runtime.go` (`handleGetNodeStatus` :352), `internal/mcp/tools_subflows.go`.

L3. `58bdeb6` holds all four fixes, the new `internal/mcp/issue459_output_fixes_test.go` (325 lines, one test per item) and the doc updates. Precedence chosen for S1: `msg` wins over `payload`; a bare `payload` now lands under `msg.payload` instead of replacing the whole message, which is the breaking half of the deprecation and is stated in the schema, both docs tables, both troubleshooting files and the CHANGELOG. For S2 the per-message arrival time already existed in `internal/nodered/comms.go` (`record` stamps `time.Now()`), so the in-scope half was the message's own `timestamp` (RFC 3339 or epoch ms, under the envelope or under `msg`); the 500-entry ring and the oldest-first order are unchanged.

L4. Gates: worker and parent both observed `go test ./internal/mcp -run TestIssue459 -count=1` green (7 subtests across the 4 items), `go test ./...` green, `go vet ./...` clean, `gofmt -l` clean, `git diff --check` clean, `scripts/complexity-check.sh` OK.

L5. Delivery slice: 562 inserted / 115 deleted lines in one commit (677 authored lines with the untracked feature document), past the ~400-line guidance. Kept as one work unit because the four items are one issue-sized change sharing the same docs files; flagged for review workload.
