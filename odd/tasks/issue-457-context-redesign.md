# Issue #457 — Node-RED context redesign
Base: `origin/main` at `5014616`. Local implementation; publishing not requested.
Delivery: `feature-branch-chain` selected for issue #457. The draft tracker `feat/issue-457-context-tracker` (`9e787d9`) targets `main`; review the child branches against their immediate bases. The writer slice exceeds the advisory review budget chiefly through deletions of the obsolete helper and its fixtures.

## Specs

S1. “Delete the helper tab at the end of each `set_context`, or deploy it disabled; document the chosen option.”
    “After `set_context` no added tab remains in `list_flows` (or it is documented and disabled).”

S2. “For `flow` and `node`, temporarily inject the helper node into the target tab, or clearly document the limitation and remove those scopes.”
    “`set_context` in the `flow` scope of a real tab is read correctly from a function node in that tab.”
    “No reiniciar nodos existentes (recomendado)”
    “Usar un despliegue limitado al auxiliar temporal. Si no se puede garantizar ese alcance, rechazar la escritura sin modificar la pestaña.”

S3. “Validate `key`: reject `.` and `[` unless an explicit `path: true` parameter is passed.”
    “`key: \"a.b[0]\"` without `path: true` → error.”

S4. “`get_context`: return the decoded value with the same structure (`{key, value, store}`) in both cases.”
    “`get_context` returns decoded JSON with the same shape with and without `key`.”

## Tasks

- T1 — S3 — inline: independent, small path validation — `2374966`, verified.
- T2 — S4 — inline: decoded read contract; shares tool registry and translation surfaces with T1/T3 — `5ba94b5`, verified.
- T3 — S1–S2 — inline: single context lifecycle unit; local checks passed; isolated verifier inspection passed, but independent Go execution is blocked on cached dependencies — `18ddfac` (unpublished).

## Review boundaries

- `feat/issue-457-context-tracker` → `fix/issue-457-context-paths`: T1 at `2dd7318`.
- `fix/issue-457-context-paths` → `fix/issue-457-context-reads`: T2 at `51d4972`.
- `fix/issue-457-context-reads` → `feat/issue-457-context-writes`: T3 at `c32045a`, plus verification and delivery notes.

## Log

- L1: “PR mergeada, cierra issue y resuelve issue #457”
- L2: PR #484 merge verified at `5014616`; #456 closed as completed. Explorer confirmed stock Node-RED has no native context write endpoint and a function in a tab cannot write context private to a different node. Node reads remain available; unsupported node writes get an explicit error. The existing `flows` deployment mode is unsuitable for S2 because it can restart the tab.
- L3: User selected “No reiniciar nodos existentes (recomendado)”. Validate nodes-only deployment on isolated Node-RED with real existing nodes; fail closed rather than fall back to a tab deploy.
- L4: Isolated Node-RED 5.0.9 baseline reproduced every reported symptom via MCP: remaining helper tab, refused real tab, unintended `a.b[0]` write, and mismatching encoded read shapes. Split the independently verifiable path rule into its own work unit while preparing the lifecycle change.
- L5: S3 RED: rejected calls created 1 helper and dispatched 6 writes before the fix. GREEN: focused test, `go test ./... -count=1` and `git diff --check` passed. Engram search unavailable (runtime contract); repository document is the recovery record.
- L6: S4 RED: the real/fixture runtime returned a keyed preview versus a store-keyed preview map; the focused test reproduced both mismatches and missing-value shape. GREEN: both record shapes, existing unknown/empty IDs, full Go suite and whitespace checks passed.
- L7: Native Node-RED 5.0.9 nodes-only probe confirmed a preexisting function read `42` from its own tab after install and cleanup and had started only once. The T3 public-tool regression was RED before the change. The MCP stdio probe with isolated Node-RED 5.0.9 and `adminAuth` passed afterward: existing function read `42`, start count stayed 1, no added entries remained on disk, path opt-in worked, keyed and list responses decoded correctly.
- L8: Full Go suite, scoped race detector, `go vet`, `gofmt` and `git diff --check` passed. Differential public MCP calls `import_flow` and `restore_backup` preserved exact stdout, stderr, exit status and HTTP write payloads.
- L9: Independent verifier inspected S1–S4 and found no blocking code defect. Its initial scratch preparation failed on the abbreviated baseline; the corrected full baseline prepared successfully and passed `git diff --check`, but the focused test did not start because required modules were absent from the verifier's offline cache. No further check attempt was authorized.
