# Roadmap

**English** | [Español](es/roadmap.md)

This page shows where the project stands: which design questions are settled,
what each released version added, and what is planned next. It is meant for
anyone deciding whether to adopt or upgrade the server, and for contributors
looking for open topics. For the day-to-day list of what you can ask your
assistant, see [Tools](tools.md); for terms such as
[tool](glossary.md#tool), [read-only mode](glossary.md#read-only-mode) or
[denylist](glossary.md#denylist), see the [glossary](glossary.md).

## Contents

- [Open risks & decisions](#open-risks--decisions)
- [Delivered versions](#delivered-versions)
- [Planned](#planned)

## Open risks & decisions

| Topic | Status |
|---|---|
| Data model with field loss | ✅ Resolved: JSON-opaque |
| Backup before write | ✅ Implemented, fail-closed |
| LLM editing strategy | ✅ Resolved in v0.5: granular by default, full rewrite as escape hatch |
| `/comms` WebSocket | ✅ Implemented with reconnect and bounded buffer |
| HTTP transport alongside stdio | ✅ Implemented |
| Bearer auth on HTTP transport | ✅ Token mandatory on non-loopback binds; server refuses to start without it |
| OAuth for web clients | ✅ OAuth 2.1 / OIDC resource server with JWKS discovery |
| **Concurrency (two LLMs editing)** | ✅ Resolved: a granular edit is built on the revisioned snapshot it deploys, so a deployment that lands in between is refused with a 409 instead of overwriting it |
| **Backup pruning** | ✅ Implemented: the rolling `NODERED_BACKUP_KEEP` window is kept (default 50, `0` disables pruning), plus each active client process/session's first successful snapshot |
| Debug buffer size | ⬜ Fixed at 500; configurable if someone hits the ceiling |
| Local query cache | ⬜ Not planned |

## Delivered versions

| Version | Scope | Status |
|---|---|---|
| v0.1 | 10 tools, 1 resource, 2 prompts, stdio transport | Released |
| v0.2 | Streamable HTTP transport, CLI with flags and subcommands | Released |
| v0.3 | Palette management: install, uninstall, enable, disable | Released |
| v0.4 | `search_nodes`, settings and runtime state — 19 tools, 3 resources, 2 prompts | Released |
| v0.5 | Read-only mode, context-efficient reads, diagnostics, context, the debug stream, granular node editing, `diff_flows`, HTTP bearer auth — 43 tools | Released |
| v0.6 | OAuth 2.1 Resource Server for hosted web connectors; npm channel with Windows binaries; SBOM + provenance on every artefact; Dependabot; SHA-pinned actions; CODEOWNERS + issue/PR templates; central NR version detection; get_runtime_info with capability matrix; startup banner with degraded-tools count — 44 tools | Released |
| v0.7 | npm-native platform packages: the main npm package lists the six native binaries as exact-version `optionalDependencies` and the postinstall downloader is gone; npm publication hardened (scope guard, serialized promotion, pinned release toolchain); `init` detects Claude Desktop before its config exists | Released (v0.7.2) |
| v0.8 | Hardening: the node denylist on every write surface, deployments validated before they reach the runtime, the editor's flat clipboard in `export_flow`/`import_flow` (breaking), no replay of mutating tools, granular edits on one revisioned snapshot, cancelable write lock, bounded JWKS refreshes, every publication channel gated on the tagged commit's CI; `init --dry-run` | Released (v0.8.0) |
| v0.9 | Security: the denylist follows subflow instances to their definitions (GHSA-9674-fhx9-vp6c); subflow output-port validation; `import_flow` warns on duplicated `http in` routes; honest capability and log guidance; release pipeline tolerates slow npm propagation | Released (v0.9.0) |
| v0.10 | Security: flow and inject ids can no longer escape their admin API path; Function node JavaScript checked before every deploy; advisory semantic warnings in `validate_flow`; `init --name` for several instances; `flow_id` alias; read tools annotated read-only | Released (v0.10.0) |
| v0.11 | Context tools redesigned (breaking `get_context` shape); admin token exchange instead of Basic auth; unregistered node types refused before deploy; `inject_node` `msg`; bounded subflow instance wires on every write path; 409 retries for granular writes; Go 1.26.12 `net/http` patches; plain-language docs and Spanish translation | Released (v0.11.1) |
| v0.12 | `get_flow` and the flows resource follow the node limit, with `force=true` for `get_flow`; HTTP transport behind a reverse proxy that keeps `Host`; `receivedAt` is always the arrival time | Released (v0.12.0) |
| v0.13 | `dry_run` previews `update_flow`, `delete_flow`, `set_flows` and `restore_backup`; `diff_flows` shows which properties changed; the tools are tested against real Node-RED versions in CI | Released (v0.13.0) |
| v0.14 | `dry_run` also previews the edits of one node, one tab or one subflow, including the wires that `prune_wires` removes | Released (v0.14.0) |

## Planned

No version is planned yet. The local query cache was considered for v0.7
and dropped: the risk table above lists it as *not planned*, and v0.7
shipped the npm-native platform packages instead.
