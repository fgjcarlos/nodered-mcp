# Issue #457 — Node-RED context redesign
Base: `origin/main` at `5014616`. Local implementation; publishing not requested.
Delivery: ask-on-risk if later publishing; forecast ~600 authored lines across the three work units (advisory, not a cap).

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
- T2 — S4 — inline: decoded read contract; shares tool registry and translation surfaces with T1/T3 — commit pending.
- T3 — S1–S2 — inline: single context lifecycle unit; shares tool registry and translation surfaces with T1/T2 — commit pending.

## Log

- L1: “PR mergeada, cierra issue y resuelve issue #457”
- L2: PR #484 merge verified at `5014616`; #456 closed as completed. Explorer confirmed stock Node-RED has no native context write endpoint and a function in a tab cannot write context private to a different node. Node reads remain available; unsupported node writes get an explicit error. The existing `flows` deployment mode is unsuitable for S2 because it can restart the tab.
- L3: User selected “No reiniciar nodos existentes (recomendado)”. Validate nodes-only deployment on isolated Node-RED with real existing nodes; fail closed rather than fall back to a tab deploy.
- L4: Isolated Node-RED 5.0.9 baseline reproduced every reported symptom via MCP: remaining helper tab, refused real tab, unintended `a.b[0]` write, and mismatching encoded read shapes. Split the independently verifiable path rule into its own work unit while preparing the lifecycle change.
- L5: S3 RED: rejected calls created 1 helper and dispatched 6 writes before the fix. GREEN: focused test, `go test ./... -count=1` and `git diff --check` passed. Engram search unavailable (runtime contract); repository document is the recovery record.
