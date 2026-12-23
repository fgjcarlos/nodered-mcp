# Contributing to nodered-mcp

`nodered-mcp` is a single-maintainer project. There is no formal triage
process, no PR template, and no human reviewer queue. Issues are the
roadmap and pull requests are the unit of work.

The shape below is what the maintainer actually does. Following it is
the single best way to get a change merged.

## Reporting a bug or requesting a feature

Open a GitHub issue. Use the title prefix convention so the maintainer
can scan the queue:

- `feat:` — new tool, new CLI subcommand, new install channel.
- `fix:` — wrong behaviour you reproduced.
- `docs:` — README, README.es, or examples drift.
- `chore:` — tooling, CI, deps.

The body should answer three questions:

1. **What did you do?** The exact command, the URL of the Node-RED
   instance, the version of `nodered-mcp` (`nodered-mcp version`).
2. **What did you expect?** Why this matters — a real flow you were
   trying to build, a real client you were trying to configure.
3. **What happened instead?** The error message, the unexpected output,
   the workaround. If you worked around it, say how.

A reproduction with a small flow JSON beats any prose description.

## Sending a pull request

The maintainer ships by squash-merging `feat|fix|docs|chore` branches
into `main`. There is no release branch and no long-lived integration
branch.

- **One branch per issue.** Branch name: `<type>/issue-<number>-<slug>`.
  Example: `feat/issue-11-update` for issue #11.
- **Conventional commit message.** The squash commit becomes the
  release note, so the headline and body stand on their own.
- **Tests in the same PR.** If your change touches Go, `go test ./...`
  must pass on the PR before the merge. New behaviour gets a test. Run
  `go test ./cmd/nodered-mcp -run <Name>` to scope to your package.
- **No code-review checkpoint has to pass.** The maintainer reads the
  diff and decides. A draft PR is fine if you want feedback before
  merging.
- **Rebase onto `main` if the diff conflicts.** The maintainer
  squash-merges; the contributor's job is to keep the branch current
  when it falls behind.

### Error wrapping

Use `fmt.Errorf("<verb> <noun>: %w", err)` to preserve the error chain.
Use `%v` only for non-error values. Never wrap an `error` with `%v`.

### What the CI gate covers

`.github/workflows/ci.yml` (runs on every push and PR):

- `gofmt -l .` — formats must be clean on Golangci-lint defaults.
- `go vet ./...`
- `go mod tidy` — working tree must be tidy.
- `go test ./...` on Linux, macOS, and Windows.
- `go test -race ./...` on Linux only — the race detector needs a
  working C toolchain, which is only dependable on the Linux runner.
  Data races are OS-independent; the matrix above exists for path
  handling, not for concurrency.
- `internal/e2e` against real Node-RED versions, on Linux only.

If your PR adds a new tool, the tool must be wired through `internal/mcp/tools.go`,
show up in the catalog in [`docs/tools.md`](./docs/tools.md), and not
regress the read/write counts already documented there.

### Testing against real Node-RED versions

`go test ./...` uses mocks and needs no Node-RED. `internal/e2e` runs the
built binary against the Node-RED versions listed in
`internal/e2e/e2e_test.go`. It needs Docker, and is skipped unless you ask
for it:

```bash
E2E_NODERED=1 go test -count=1 -v ./internal/e2e
```

Add `-run 'TestNodeRed/4.0.9'` to test one version. Each one is a disposable
container on a random local port, so your own Node-RED is never used. If you
interrupt the run, remove what is left with
`docker rm -f $(docker ps -aq --filter label=nodered-mcp-e2e)`.

Run it when you change how the server talks to Node-RED. To test a new
version, add its image tag and digest to the list.

### Keeping tool counts accurate

Run `go test ./internal/mcp/ -run TestFull` to verify the total tool count and
`go test ./internal/mcp/ -run TestReadOnly` to verify the read-only subset.

When adding or removing tools, update the catalog in [`docs/tools.md`](./docs/tools.md).
The constants `totalTools` and the `readOnlyTools` slice in
`internal/mcp/tools_test.go` are the source of truth; `docs/tools.md` mirrors them.
The CI gate enforces this parity via `TestReadmeSyncWithRegistry`.

## Translation policy

English is the source of truth; every user-facing document also has a
Spanish twin:

- `README.md` and `README.es.md` at the repository root.
- Every page in `docs/` and its twin with the same file name in
  `docs/es/` (for example `docs/configuration.md` and
  `docs/es/configuration.md`).

Each pair is kept in lock-step: when you change an English page, update
its Spanish twin in the same commit, and say so in the PR body. A new
page needs both versions. Every page starts with the language switcher
under its title (`**English** | [Español](es/<page>.md)` in English,
`[English](../<page>.md) | **Español**` in Spanish).
`TestDocsHaveSpanishTwins` (`internal/mcp/docs_i18n_test.go`) fails
when a twin or a switcher is missing; it cannot tell whether the content
matches, so reviewers check that.

What does **not** get translated:

- `docs/audits/` — dated historical reports, kept as written.
- Code, comments, CLI flags, env-var names, tool names and command
  output quoted in the docs — they stay English in both versions.
- GitHub issue and PR bodies — also English, unless the reporter
  writes in Spanish first.

If a Spanish contributor opens an issue or a comment in Spanish,
reply in Spanish. Do not demand they switch to English.

## Release process

The release pipeline is fully tag-driven. The maintainer does the
following by hand once per release:

1. Bump `package.json` (`version`). Commit: `chore(npm): bump
   wrapper to X.Y.Z`.
2. Push the commit to `main`.
3. `git tag -a vX.Y.Z` and `git push origin vX.Y.Z`.

Four GitHub Actions fire on the tag, and none of them publishes
anything until the tagged commit has passed the test suite.

- `ci.yml` — runs for the tag as well as for `main` and pull
  requests, so the tagged commit has a CI run of its own.
- `release.yml` — starts with a `gate` job that calls `ci.yml` as a
  reusable workflow. The gate runs against the tagged commit (the
  caller's `github.sha`) and every job that publishes hangs from it
  through `needs`, so a failing test, race or vet publishes nothing.
  After the gate, goreleaser publishes the six binaries, six SBOMs
  and `checksums.txt` to the GitHub release.
- `docker.yml` — same `gate` job, then the multi-arch image is pushed
  to `ghcr.io/fgjcarlos/nodered-mcp`.
- `npm.yml` — gated on `release.yml`. After release.yml reports
  success, npm.yml checks out the exact commit the gated release run
  built (`workflow_run.head_sha`) and confirms the tag resolves to
  that commit, confirms `package.json` version agrees with the tag,
  runs `scripts/release-gate.js` to
  verify the GitHub Release carries `checksums.txt`, at least one
  tarball, and at least one SBOM (with a structurally valid
  `checksums.txt`), and only then publishes `@fgjcarlos/nodered-mcp`
  to npmjs. Any failure inside the gate exits non-zero before
  `npm publish` is touched, so a half-built release cannot ship a
  working npm wrapper. The wrapper's postinstall reads `version`
  straight from `package.json` (#227 / #242), so the gate is the
  single source of truth.

The moving `latest` reference — the GitHub "Latest release" badge, the
`:latest` image tag and the `latest` npm dist-tag — follows one rule
in all three channels (`scripts/release-latest-guard.js`): only a
stable tag that is the newest stable version in the repository takes
it. A prerelease, or a re-run of an older tag, publishes its exact
version and leaves `latest` where it is.

A new release is justified when there is a user-visible change: a new
tool, a new subcommand, a new install channel, a fixed bug. Pure docs
changes do not get a release.

## Communication

Comments on issues and pull requests are the only channel. There is no
Discord, Slack, or mailing list.

A PR that has been silent for a couple of weeks is fair game to be
closed. Reopen it once there is new context.

## What the maintainer will not do

- Accept a PR that bundles multiple unrelated issues. One issue, one
  branch, one PR. If you have two findings, open two pull requests.
- Accept a PR that introduces a new dependency without justifying it
  in the PR body. The project tracks four runtime dependencies; the
  bar for adding a fifth is "no stdlib alternative, no standard
  alternative".
- Accept a PR that bypasses the backup-before-write guardrail. Every tool
  that mutates the flow configuration currently snapshots before it ships;
  the design rationale is in
  [`docs/architecture.md`](./docs/architecture.md).
