# Issue 478 — validate_flow gets create/update context for the z check

Feature branch: `fix/issue-478-validate-flow-mode`. Base: `main` at 146ef3a.
Source issue: https://github.com/fgjcarlos/nodered-mcp/issues/478

## Specs

S1. Quote (acceptance criterion): "A create-shaped document is never reported
with `bad_z`, whatever provisional `z` it uses."

S2. Quote (acceptance criterion): "An update-shaped document whose `z` points at
another tab is still flagged, even when the document omits its top-level id — or
the tool documents explicitly why it cannot be."

S3. Quote (acceptance criterion): "For both payloads, the validator's verdict
matches what `create_flow` / `update_flow` actually do."

S4. Quote (proposed fix, option 1 — the one the issue recommends): "A
`mode: "create" | "update"` parameter (plus the tab id for update) on
`validate_flow`, defaulting to today's behaviour. Schema + help text +
`docs/tools.md`, no HTTP."

S5. The two payloads of the issue, verbatim, which "differ only in whether they
carry a top-level `id`":

```
{"id":"tab1","label":"Home","nodes":[{"id":"n1","type":"inject","z":"flow1","x":100,"y":80,"wires":[]}]}
```

```
{"label":"Home","nodes":[{"id":"n1","type":"inject","z":"tabB","x":100,"y":80,"wires":[]}]}
```

And the issue's table of expected verdicts:

```
| payload | `validate_flow` today | write path |
| --- | --- | --- |
| id + foreign z (create intent) | `bad_z` | `create_flow` accepts and deploys |
| no id + foreign z (update intent) | no issue | `update_flow` refuses |
```

S6. Quote (`CONTRIBUTING.md`): "If this PR touches README content, README.es.md
is updated in the same commit"; the same policy applies to `docs/tools.md` and
`docs/es/tools.md` (the Spanish twin). Quote (PR template): "New behaviour ships
with a test in the same PR."

S7. Quote (issue, "Files"): "`internal/nodered/validate.go` (`checkZRef`),
`internal/mcp/tools.go` (`validate_flow` schema and description),
`internal/mcp/tools_flows.go` (`handleValidateFlow`), `docs/tools.md`."

## Tasks

| ID | Specs | Route | Commit |
| --- | --- | --- | --- |
| T1 | S1-S7 | gentle-ai-worker: schema + validator + help + docs (en/es) + tests + CHANGELOG | 98c574b |
| T2 | S1-S7 | parent inline verification (Risk: none) | 98c574b |

## Log

L1. User request, verbatim: «Resuelve la issue #478»

L2. Issue body read via `gh issue view 478`. Labelled `bug`, `validation`, P3,
OPEN, no PR. It is the recorded follow-up to #452 (PR #479, merged). The issue
names two options; option 2 is the status quo that produces the false negative,
so only option 1 (S4) meets S1-S3. The user had been told the choice was between
the two options or the issue's recommendation, and answered with L1 without
picking: the issue's recommendation (option 1) is taken.

L3. Parent decisions that the issue leaves open, taken to keep the change minimal:
- The tab id parameter for update mode uses the same name `update_flow` uses for
  its tab id, so the two tools read alike.
- In `mode: "update"` the tab id is the parameter when given, else the document's
  top-level `id`. With neither, the tool refuses with an explicit message naming
  what is missing — that is S2's "documents explicitly why it cannot be" branch;
  falling back silently to "no issue" would be the false negative itself.
- `mode` applies to the tab document shape only. A flat array carries its own
  tabs and is judged as today regardless of `mode`; the help text says so.
- `mode: "create"` suppresses only the `z` ownership rule (`bad_z`); every other
  rule of the validator still applies.
- `ValidateFlows(raw RawFlow)` keeps its signature and today's behaviour for its
  existing callers; the mode-aware entry point is added alongside it, so no
  caller the issue did not name changes behaviour.
- Invalid `mode` values are refused by the schema enum, not by hand-written code.

L4. Risk: none. `checkZRef` has one caller, the validator (validate.go:258); the
write paths use the separate `validateZRef` (edit.go:501), which this change does
not touch. Adding an optional parameter is not a contract change. The diff adds
tests alongside the behaviour, so a regression is catchable.

L5. T1, first writer pass: PARTIAL. S1, S2, S4-S7 implemented, but S3 (the
agreement test) was not, and the diff carried duplication L3 does not call for:
two flat-array detections, an exported `ValidateFlowWithMode` with one caller, a
dead `checkZRef` wrapper, and `id`/`flow_id` re-declared by hand. Relaunched the
writer with the trimmed scope (S3 test, collapse the entry points, reuse
`flowTabIDArgs`, align the mode error with the `detail must be ..., got %q`
convention of `handleListFlows`). Second pass completed.

L6. T2, parent review of the second pass. Observed green: `go test ./...` all
packages ok, `gofmt -l .` empty, `go vet ./...` clean; the S3 test
`TestIssue478_ValidatorAgreesWithFlowWrites` asserts both sides for both payloads.
Two inline refinements by the parent, both re-verified (focused tests, then full
suite green again):
- `internal/mcp/tools.go`: the hand-declared `id`/`flow_id` replaced by
  `flowTabIDArgs(...)`, the helper `update_flow`/`get_flow`/`delete_flow` use; it
  emits the identical descriptions in one line.
- `internal/mcp/tools_flows.go`: the two identical id-reading branches collapsed
  into one, and a tab id supplied without `mode=update` is now refused instead of
  silently ignored — with the default mode, an `id` would have been dropped and
  the S5 second payload would have returned "no issue", the very false negative
  of this issue one missed argument away. Pinned in `TestHandleValidateFlow_Mode`.

L7. Slice: 205 authored changed lines in one code commit (98c574b), tests and
bilingual docs alongside the behaviour; this evidence commit closes the feature.
