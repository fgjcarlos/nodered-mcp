# Issue 477 — instance-port rule on whole-configuration paths

Feature branch: `fix/issue-477-whole-config-instance-ports`. Base: `main` at c4b39b1.
Source issue: https://github.com/composedof2/nodered-mcp/issues/477

## Specs

S1. `set_flows` refuses a configuration whose subflow instance is wired past its
definition's outputs, with the `instantiate_subflow` message, and sends no
deployment (no `POST /flows`).

S2. `update_flow` refuses the same instance in a tab document, and sends no
deployment.

S3. `restore_backup` refuses the same instance from a snapshot, and writes nothing.

S4. A configuration that carries the instance but not its definition is not refused
for the port count (the count is unknown), and is still refused as a missing subflow
by the checks that already exist.

S5. The fix moves the instance-port rule into the validation the whole-configuration
paths already share — the function behind `validateTabEntries`/`effectiveConfigIssues`
that walks every entry of the flat array — so `set_flows`, `update_flow` and
`restore_backup` judge an instance exactly as `add_node` does. The instance's
definition is resolved from the same flat array, so a configuration that carries
both is judged without a second read. The refusal message is the one
`instantiate_subflow` already uses.

S6. Existing behaviour is preserved: an instance whose definition is present and
whose wires fit its outputs is still accepted; link-node and instance wire
tolerance described in `validate_deploy.go` is unchanged.

## Tasks

| ID | Specs | Route | Commit |
| --- | --- | --- | --- |
| T1 | S1-S6 | gentle-ai-worker implementation + focused tests | c0b5f98 |
| T2 | S1-S6 | gentle-ai-verify independent verification (Risk: item 3) | c0b5f98 |

## Log

L1. User request, verbatim: «Resuelve la issue #477»

L2. Issue body read via `gh issue view 477`. Acceptance criteria quoted as S1-S4;
the "Proposed fix" section quoted as S5. Issue is labelled `bug`, `[P2]`, state OPEN.
`#472` and `#473` are already merged on `main`, so the rule and its message exist.

L3. Risk: item 3 — the change edits shared whole-configuration validation that
`set_flows`, `update_flow` and `restore_backup` all consume, so independent
verification is required.

L4. T1 (writer `gentle-ai-worker`, commit c0b5f98). `instance_ports.go` extracts
`readInstanceWires`/`instanceWires` from `validateInstancePorts`, which now
delegates to it; `validate_deploy.go` replaces `configIndex.subflows`
(`map[string]bool`) with `subflowOutputs` (`map[string]int`), adds
`IssueInstancePort` and `instancePortIssue`/`instancePortIssues`, and applies the
rule from both `configIndex.issues` and `validateTabEntries`. RED: 3 new tests
failed with "expected the write to be refused" before the change; GREEN: those 3
plus `TestValidateInstancePorts` pass. Full `internal/nodered` and `internal/mcp`
suites green; `go vet` clean.

L5. T2 (verifier `gentle-ai-verify`, independent probes against a c4b39b1 copy).
Verdicts: S1-S6 PASS. Message is the single shared `instanceWiresError` used by
`instantiate_subflow` and the edit paths, not a duplicated string; the definition
comes from `ix.subflowOutputs` built in `newConfigIndex`, so no extra request
fires. S4 confirmed by asserting the refusal names a missing definition and does
not mention outputs. `subflowDefinitionOutputs` (edit paths) and
`configIndex` both read the output count through `subflowOutputCount`, so their
treatment of a definition without an `out` field is identical — the writer's
noted strictness is parity, not a divergence.

L6. Findings the verifier raised, unnamed in the spec, accepted as inherent to
S5's shared walk (not scope creep to fix, and deliberately not pinned by new
tests): `update_subflow` with `prune_wires` now refuses when an unrelated
instance in the same tab is over-wired, and `validate_flow` now reports the new
`instance_port` issue kind. Both are the same configuration being judged invalid
by the rule the issue asked for, symmetric with the missing-subflow rule those
paths already applied.

L7. Slice: 256 authored changed lines in the single code commit, tests and
CHANGELOG alongside the behaviour.
