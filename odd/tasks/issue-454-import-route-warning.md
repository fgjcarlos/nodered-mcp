# Issue #454 — import_flow warns about an HTTP route side effect that does not happen
Source: https://github.com/fgjcarlos/nodered-mcp/issues/454
Branch: `fix/issue-454-import-route-warning` (from `origin/main` @ e4555cb). Status: implementation and checks complete, not pushed. One work-unit commit plus this document.

## Specs

S1. User authorization verbatim: "Resuelve la issue #454".

S2. Issue problem statement verbatim: "`import_flow` warns that deleting the copy also cancels the original's HTTP route. On Node-RED 5.0.9, after `delete_flow` of the copy, `/mcp-stress` kept answering 200."

S3. Issue proposed fix verbatim: "Check in which versions this really happens. If it happens in no supported version, remove the sentence and keep only the duplicate-route warning. If it happens in older versions, gate it on the version."

S4. Issue acceptance criteria verbatim: "- [ ] The warning only appears on versions where it is true."

S5. Files named by the issue verbatim: "`internal/mcp/clipboard.go` (`handleImportFlow` :59)." The sentence itself lives one call deeper, in `internal/mcp/clipboard_routes.go` (`routeCollisionNotice`, :85-95); `clipboard.go:106` only appends its result.

S6. Parent decision, binding: do **not** gate on a version, because the mechanism is not version-specific. The `http in` close handler that unregisters the route is byte-identical in Node-RED 5.0.9 and 5.0.10 (`@node-red/nodes/core/network/21-httpin.js`: on `close` it splices every `RED.httpNode._router.stack` entry whose `route.path` and method match the node). `removeFlow` deletes the copy through `setFlows`, which closes the removed flow's nodes, so that handler does run. Whether the original's handler survives depends on where its entry sits in the Express stack: the close handler splices while iterating with `forEach`, so an entry adjacent to the removed one is skipped and keeps serving. The 5.0.9 stress test (route still answering 200) and the 5.0.10 session where the same deletion left the original route 404 are therefore both explained without a version difference, and no runtime probe or version gate can predict the outcome for a given instance.

S7. Binding result text. `routeCollisionNotice` keeps naming the colliding routes and replaces the false certainty with the mechanism plus its consequence being conditional. Exact string produced when one route collides:

    ` These http in routes of the copy are already served on this instance: [get] /hello by node "n1" on tab "t1" ("Flow 1"). Node-RED removes every handler entry registered for a path when a node serving it is closed, so deleting the copy can leave the original route unanswered until its tab is redeployed (disable_flow + enable_flow, or any deploy of that tab).`

That is: prefix and joining unchanged, the `" Both copies stay registered"` preamble is removed, and the trailing certainty (`also unregisters the original route`) becomes `can leave the original route unanswered`, keeping the existing redeploy remedy.

S8. Everything that repeats the removed claim changes in the same unit:
- `internal/mcp/clipboard_routes.go`: the `routeCollisionNotice` return string and the package comment at :3-6, which explains the side effect as fact. The replacement comment states the mechanism (the close handler removes every matching Express entry) and that the original only loses its route when its entry is not spared by the splice, which is why #454 did not reproduce it.
- `internal/mcp/clipboard_issue409_test.go:94-101`: the `want` suffix and its test comment (`... and the redeploy`). Add to that test, or beside it, the acceptance assertion: the notice must not contain `unregisters` (the false certainty) and must state that deleting the copy `can leave the original route unanswered`, so the claim cannot silently drift back to a certainty or disappear. Keep the existing collision and no-collision cases green.
- `docs/tools.md:312` (`import_flow` row): the same conditional wording as S7, English, no version claim.
- `CHANGELOG.md` under `## [Unreleased]` → `### Fixed`: one entry, English, Keep a Changelog style, naming #454: `import_flow` no longer states that deleting the imported copy always unregisters the original `http in` route; it explains that Node-RED drops the handler entries registered for a path when a node serving it closes, so the original route can stop answering until its tab is redeployed. The notice still names the route, node and tab that already serve it.
- If any other file repeats the sentence or its Spanish wording (search for `unregisters`, `desregistr`, `redeployed`, `redeploy`, `desplegar`), trim it the same way; the reviewer-added i18n and README sync tests must stay green.

S9. Repository checks that must stay green: `go build ./...`, `go vet ./...`, `go test ./...`, `gofmt -l .` (empty), `git diff --check`, and `bash scripts/complexity-check.sh`.

## Tasks

- [x] T1 → S2–S8 | `internal/mcp/clipboard_routes.go`, `internal/mcp/clipboard_issue409_test.go`, `docs/tools.md`, `docs/es/tools.md`, `CHANGELOG.md` | `624bd5e`
- [x] T2 → S9 | `go build ./...`, `go vet ./...`, `go test ./...`, `gofmt -l .`, `git diff --check`, `bash scripts/complexity-check.sh` observed by the writer and re-run by the parent (`TestIssue409` green after the change)
- [x] T3 → all | `624bd5e` — one work-unit commit on `fix/issue-454-import-route-warning` (5 product files, superseded `dba9ef5`)
- [x] T4 → S6–S8 | reword the notice to the conditional claim of S7 in the same five files (code, test guard, both doc rows, changelog) | `624bd5e` (squashed with T1-T3 into one work-unit commit)

## Log

L1. Resuelve la issue #454

L2. Issue body verbatim:

> Source: stress test of 2026-11-26 against a local Node-RED 5.0.9 (`adminAuth` enabled), nodered-mcp v0.10.0, commit `7144e47`.
>
> **Type:** bug · **Priority:** P3
>
> ## Problem
> `import_flow` warns that deleting the copy also cancels the original's HTTP route. On Node-RED 5.0.9, after `delete_flow` of the copy, `/mcp-stress` kept answering 200.
>
> ## Proposed fix
> Check in which versions this really happens. If it happens in no supported version, remove the sentence and keep only the duplicate-route warning. If it happens in older versions, gate it on the version.
>
> **Files:** `internal/mcp/clipboard.go` (`handleImportFlow` :59).
>
> ## Acceptance criteria
> - [ ] The warning only appears on versions where it is true.

L3. First unit (`dba9ef5`): the notice stopped naming the deletion side effect, and the four repeaters listed in L6 were trimmed with it. Reduced to the bare collision, the message lost the warning the runtime does support.

L4. Parent evidence for S6, gathered before the second unit: `@node-red/nodes@5.0.9/core/network/21-httpin.js` (fetched from unpkg) and the installed 5.0.10 copy carry the same `close` handler, which splices every `RED.httpNode._router.stack` entry matching `route.path === node.url` and the method while iterating with `forEach`, so an entry adjacent to the removed one is skipped; `@node-red/runtime/lib/flows/index.js` `removeFlow` goes through `setFlows`, which closes the removed flow's nodes, so the handler does run on `delete_flow`. The earlier 5.0.10 session observed the original route 404 after deleting the copy (saved in memory as `nodered-mcp/observed-limitations`), while #454 observed 200 on 5.0.9: the difference is Express stack adjacency, not the version, so under S3 the claim becomes conditional instead of version-gated.

L5. Parent decision on the S8 repeaters: `docs/es/tools.md:344` carries the same claim in Spanish, so it changes with the English row (the project keeps one English changelog). The released v0.10.0 CHANGELOG bullet for #409 keeps its original wording: released sections record what shipped and stay immutable.

L6. Repeat locations found by a repository-wide search for the claim: the string in `internal/mcp/clipboard_routes.go:93-94`, the file header comment (`:3-6`), the assertion in `internal/mcp/clipboard_issue409_test.go:94-101`, `docs/tools.md:312`, `docs/es/tools.md:344` and the `[Unreleased]` changelog entry this work adds.
