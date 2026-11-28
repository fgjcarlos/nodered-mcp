# Issue #453 — Retry single-flow writes on 409 version_mismatch
Source: https://github.com/fgjcarlos/nodered-mcp/issues/453
Branch: `fix/issue-453-retry-version-conflict` (from `origin/main` @ 4e9aa81). Status: in progress.

## Specs

S1. User authorization verbatim: "Resuelve la issue #453".

S2. Issue problem statement verbatim: "Under concurrent writes no change is lost (`rev` works), but 15 of 24 writes failed with a raw 409. The agent has to retry by hand."

S3. Issue proposed fix verbatim: "In operations that modify a single flow (`add_node`, `update_node`, `connect_nodes`, …), on a 409: re-read the flow, reapply the change and redeploy. Up to 3 attempts with a short random backoff. If they still fail, a clear error: "another client modified the flows; retry"."

S4. Issue acceptance criteria verbatim: "- [ ] 24 concurrent writes on different nodes all succeed. - [ ] No write is lost (check the final state). - [ ] A real conflict on the same node is not overwritten blindly."

S5. Files named by the issue verbatim: "`internal/nodered/edit.go`, `internal/nodered/flows_update.go`."

S6. Preserve the existing write contract from issue #328 (already merged, `internal/nodered/errors.go`, `internal/mcp/retry_test.go`): a write is replayed only where idempotency is demonstrated. A `409 version_mismatch` answer is a deterministic refusal (the runtime did not apply the write), so re-read + reapply is authorized there and only there. An ambiguous transport failure (connection closed after the POST) must still send exactly one POST and report an indeterminate state. No read path loses its current retries.

S7. Interpretation of the third acceptance criterion, binding for verification: a same-node conflict is not replayed blindly. When the retry re-reads the flow and the target node is no longer in the state the caller's change was computed from (the node was deleted, or its content changed relative to the flow the change was built on), the operation stops and returns the clear conflict error instead of redeploying over the other client's value. Writes on different nodes of the same flow still converge.

S8. Exhaustion error text verbatim from the issue: "another client modified the flows; retry". Report it as an actionable API error carrying the 409 status and the number of attempts.

S9. Repository checks that must stay green: `go build ./...`, `go vet ./...`, `go test ./...`, `gofmt -l`, `git diff --check`, and `bash scripts/complexity-check.sh` (gocyclo baseline per function; new or changed functions must not exceed theirs).

## Tasks

- [x] T1 → S2–S8 | `internal/nodered/edit.go`, `internal/nodered/flows_update.go`, `internal/nodered/errors.go`, `internal/nodered/flows.go` plus regressions in `concurrency_test.go`, `edit_snapshot_test.go`, `flows_update_test.go` and `internal/mcp/issue453_conflict_message_test.go`; docs updated where the write guarantee is described | `5d49fd4` (code+tests), docs slice below
- [x] T2 → S9 | `go build ./...`, `go vet ./...`, `go test ./...`, `gofmt -l .`, `git diff --check` and `bash scripts/complexity-check.sh` (OK) observed by the writer and re-run by the parent
- [x] T3 → S4, S7 | independent verifier: S2–S9 met, own fixtures and its own operation (`add_node`), 24 writers converged, same-node conflict stopped with one POST and the other value intact, transport and non-`version_mismatch` 409 paths not replayed
- [x] T4 → all | commits `5d49fd4` (behavior + regressions, 554 authored lines) and the docs slice below on `fix/issue-453-retry-version-conflict`

## Log

L1. Resuelve la issue #453

L2. Issue body verbatim:

**Type:** enhancement · **Priority:** P2

## Problem
Under concurrent writes no change is lost (`rev` works), but 15 of 24 writes failed with a raw 409. The agent has to retry by hand.

## Proposed fix
In operations that modify a single flow (`add_node`, `update_node`, `connect_nodes`, …), on a 409: re-read the flow, reapply the change and redeploy. Up to 3 attempts with a short random backoff. If they still fail, a clear error: "another client modified the flows; retry".

**Files:** `internal/nodered/edit.go`, `internal/nodered/flows_update.go`.

## Acceptance criteria
- [ ] 24 concurrent writes on different nodes all succeed.
- [ ] No write is lost (check the final state).
- [ ] A real conflict on the same node is not overwritten blindly.

L3. Source of the issue: stress test of 2026-11-26 against a local Node-RED 5.0.9 (`adminAuth` enabled), nodered-mcp v0.10.0, commit `7144e47`.

L4. Parent interpretation recorded as S7 before any write: the third acceptance criterion is enforced as a guard that compares the watched node against the snapshot the change was computed from, so a same-node conflict stops instead of merging. Binding for verification.

L5. Worker RED on the base: 24 concurrent `update_node` writes produced 12 refused POSTs and 12 lost writes (`accepted deployments = 12, want 24`), the same-node case returned the raw 409, exhaustion returned the raw 409. GREEN on the branch: `go test ./internal/nodered -run 'Concurrent|Conflict|Preserve|TabOrder' -count=1` ok, full suite ok, `gofmt -l` clean, `git diff --check` clean, complexity gate OK with `editFlow` at gocyclo 14 (baseline 15).

L6. Independent verifier (own scratch copy of the worktree against base `4e9aa81`) reported S2–S9 met, using its own fixtures and `add_node`: 24 concurrent writers, all 24 ids present with correct content and every external change preserved; same-node changed and deleted variants stopped with `FlowConflictError`, one POST, the other client's value intact; exhaustion made exactly 3 POSTs and 3 GETs with the byte-exact message; an ambiguous transport failure stayed TransportError with one POST; a 409 `flow_type_mismatch` and an HTTP 500 were not replayed; whole-config writes unchanged.

L7. The verifier proposed one durable MCP-surface regression; a second worker added `internal/mcp/issue453_conflict_message_test.go` (`TestUpdateNodeConflictExhaustionIsVisibleOnTheToolSurface`), RED on the base (1 POST, raw 409 text), GREEN on the branch (`updating node: another client modified the flows; retry`, 3 POSTs). Parent re-ran it plus the nodered concurrency/conflict set: both ok.

L8. Slice boundary: `5d49fd4` holds the behavior and its regressions (554 authored lines, above the ~400 heuristic because the retry loop, the guard and the four regressions travel together); the documentation and this record ship in the following slices.

L9. Known limits recorded by the workers and accepted: each attempt writes its own pre-write backup (up to 3 per exhausted edit); whole-configuration writes (`update_flow`, `set_flows`, `restore_backup`) still fail closed on the first 409; the tool layer prefixes `updating node: ` and does not display the attempt count, which stays on the error chain.

L10. User request verbatim: "Añade esa línea a la documentación y abre PR." — `docs/tools.md` and `docs/es/tools.md` now state that the same-node guard compares the whole watched node, so a concurrent change to a different property of that same node also stops the retry and no per-property merge is attempted. That whole-node comparison without a per-property merge is the documented limit.

L11. Published: branch `fix/issue-453-retry-version-conflict` pushed to origin and PR #480 opened against `main` (https://github.com/fgjcarlos/nodered-mcp/pull/480) with `Closes #453`. Local checks before the push: full `go test ./...`, `bash scripts/complexity-check.sh` OK. Native review stays off by the user's earlier decision for this clone.

L12. Remote CI green on PR #480 for head `52b59ae`: run 46188701533 passed `check`, `test` on ubuntu/macos/windows, `race`, `npm-wrapper` on ubuntu/windows, `docker-smoke`, `cross-build`, `release-snapshot`, `release-artifact-smoke` on ubuntu/windows/macos and the GitGuardian security check. No failing or skipped job. This is the last record commit for the change; the run caused by it is reported outside this document. Issue #453 stays open pending the human deciding on the merge; no push, merge or closure happens beyond what is written here.
