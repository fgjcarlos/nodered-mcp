# nodered-mcp

**English** | [Español](README.es.md)

An [MCP (Model Context Protocol)](https://modelcontextprotocol.io)
server, written in Go, that exposes the Node-RED admin API to AI
clients as tools, resources, and prompts.

```mermaid
flowchart LR
  client["MCP client<br/>(Claude, Cursor, …)"]
  server["nodered-mcp<br/>(this binary)"]
  nr["Node-RED :1880"]
  client -- "stdio / HTTP" --> server
  server -- "HTTP" --> nr
```

`nodered-mcp` is provider-agnostic. The same binary works with any
MCP-capable client — Claude Desktop, Claude Code, Cursor, VS Code,
Gemini CLI, OpenCode, Pi, Cline — regardless of the underlying
model.

## Contents

- [Install](#install)
- [Docker](#docker)
- [HTTP rate limiting](#http-rate-limiting)
- [Documentation](#documentation)
- [Safety](#safety)
- [Development](#development)
- [License](#license)

New to MCP or Node-RED? Start with the
[getting-started guide](./docs/getting-started.md).

## Install

Three channels are supported. Pick the one that fits:

### Supported platforms (npm channel)

The npm package ships prebuilt native binaries for every common
desktop platform via `optionalDependencies`. npm resolves the right
one for your machine at install time — you do not need to pick
anything:

| OS      | Architectures                  | npm package                                       |
| ------- | ------------------------------ | ------------------------------------------------- |
| Linux   | x64, ARM64 (Raspberry Pi, AWS Graviton) | `@fgjcarlos/nodered-mcp-linux-{x64,arm64}` |
| macOS   | x64 (Intel), ARM64 (Apple Silicon M1/M2/M3/M4) | `@fgjcarlos/nodered-mcp-darwin-{x64,arm64}` |
| Windows | x64, ARM64 (Snapdragon X / Surface Pro X) | `@fgjcarlos/nodered-mcp-win32-{x64,arm64}` |

The six `@fgjcarlos/nodered-mcp-<plat>-<arch>` packages are internal
platform packages — you install the main `@fgjcarlos/nodered-mcp`
package and npm pulls the matching one. Each platform package
declares an `os`/`cpu` filter so npm only downloads the binary that
matches your machine. For unsupported architectures (e.g. Linux
PowerPC, FreeBSD), use `go install` or Docker instead.

```bash
# npm — Linux, macOS and Windows on amd64/arm64. Recommended.
npm install -g @fgjcarlos/nodered-mcp
```

```bash
# go install — for anyone with a Go toolchain.
go install github.com/fgjcarlos/nodered-mcp/cmd/nodered-mcp@latest
```

```bash
# Docker — pull the image, then follow the complete startup example below.
docker pull ghcr.io/fgjcarlos/nodered-mcp:latest
```

The npm channel ships native binaries per platform through npm's
own `optionalDependencies` registry mechanism. Running `npm install -g
@fgjcarlos/nodered-mcp` resolves one of six scoped platform packages
(`@fgjcarlos/nodered-mcp-<plat>-<arch>`) via npm's `os`/`cpu` filter,
and the wrapper at `bin/nodered-mcp.js` re-execs the matching
executable. No lifecycle scripts run during install — `npm install -g
--ignore-scripts @fgjcarlos/nodered-mcp` works for environments that
disable postinstall scripts. Registry integrity replaces the legacy
checksum-verified GitHub downloader.

The GitHub Release still ships the same six `.tar.gz` archives for
direct downloads (e.g. `go install`-style consumers and CI caches),
but the npm channel no longer downloads them at install time.

After install, generate the snippet for your MCP client:

```bash
# 2. Generate the snippet for your MCP client
nodered-mcp init --write

# 3. Restart your MCP client; 44 tools appear under the "nodered" server
```

Need help? See [`docs/troubleshooting.md`](./docs/troubleshooting.md).

## Docker

The image serves streamable HTTP on port `8090`. It does not contain an
MCP token or a Node-RED URL: a token cannot be safely baked into an image,
and `host.docker.internal` is not available on every Docker platform.

Set a token in your shell, then start the container with an explicit
Node-RED URL and a loopback-only published port:

```bash
export MCP_HTTP_TOKEN="$(openssl rand -hex 32)"

docker run --rm --name nodered-mcp \
  --publish 127.0.0.1:8090:8090 \
  --volume nodered-backups:/var/lib/nodered-mcp/backups \
  --env MCP_HTTP_TOKEN \
  --env NODERED_URL=http://host.docker.internal:1880 \
  ghcr.io/fgjcarlos/nodered-mcp:latest
```

On Docker Desktop (macOS or Windows), `host.docker.internal` reaches a
Node-RED instance running on the host. Send MCP requests to
`http://127.0.0.1:8090/mcp` with `Authorization: Bearer $MCP_HTTP_TOKEN`.
The token is required even with a loopback-only published port because the
container listener binds all of the container's interfaces.

On Docker Engine for Linux, add Docker's host-gateway mapping before using
that hostname:

```bash
docker run --rm --name nodered-mcp \
  --add-host host.docker.internal:host-gateway \
  --publish 127.0.0.1:8090:8090 \
  --volume nodered-backups:/var/lib/nodered-mcp/backups \
  --env MCP_HTTP_TOKEN \
  --env NODERED_URL=http://host.docker.internal:1880 \
  ghcr.io/fgjcarlos/nodered-mcp:latest
```

If Node-RED is another container, use a shared Docker network and its
service or container name instead; this works on Docker Desktop and Linux:

```bash
docker network create nodered-mcp
docker network connect nodered-mcp node-red

docker run --rm --name nodered-mcp \
  --network nodered-mcp \
  --publish 127.0.0.1:8090:8090 \
  --volume nodered-backups:/var/lib/nodered-mcp/backups \
  --env MCP_HTTP_TOKEN \
  --env NODERED_URL=http://node-red:1880 \
  ghcr.io/fgjcarlos/nodered-mcp:latest
```

The `nodered-backups` volume is where the image writes the snapshot it takes
before every mutating call that changes the flow configuration
(`NODERED_BACKUP_DIR`). Keep it mounted: without
it the snapshots live in the container's writable layer and are lost when the
container is recreated. `docker run --rm` removes the container, not the
named volume, so recreating the container keeps the history of snapshots. The
rolling retention window also preserves the first successful pre-change snapshot
of each active client process/session. Separate server processes sharing a backup
directory can still prune one another's session snapshots, so use a separate volume per
Node-RED instance.

Replace `node-red` with the actual container or Compose service name. Do not
publish port `8090` beyond loopback unless the host firewall and transport
authentication are configured for that exposure.

## HTTP rate limiting

The HTTP transport limits requests to **1 request per second per source IP**, with a burst of **10**. MCP clients should initialize once and reuse the MCP session for subsequent calls rather than re-initializing for every request.

Configure the limiter with these environment variables:

| Variable | Default | Description |
|---|---:|---|
| `MCP_HTTP_RATE_PER_SEC` | `1` | Steady-state requests per second per source IP. |
| `MCP_HTTP_RATE_BURST` | `10` | Maximum burst of requests per source IP. |
| `MCP_HTTP_RATE_DISABLED` | `false` | Set to `true` to disable rate limiting. |

## Node-RED admin authentication

When Node-RED has `adminAuth` enabled, prefer `NODERED_USERNAME` and
`NODERED_PASSWORD`. The client exchanges them for an in-memory bearer token
and renews it automatically. A manually supplied `NODERED_TOKEN` takes
precedence, expires (after seven days by default for Node-RED login tokens),
and must be replaced manually. Use HTTPS for remote instances.

## Documentation

When using [flow-tab tools](./docs/tools.md#flows) such as `get_flow`, pass
`flow_id` or the original `id`. If you pass both, they must match. Node tools
such as `add_node` still use `flow_id` for the tab.

The full documentation lives in [`docs/`](./docs/); the
[index](./docs/README.md) lists every page. New to MCP or Node-RED? Start
with the [getting-started guide](./docs/getting-started.md).

| Doc | Covers |
|---|---|
| [`docs/getting-started.md`](./docs/getting-started.md) | New to MCP or Node-RED? Start here: what this is, install, first conversation |
| [`docs/glossary.md`](./docs/glossary.md) | Plain-language definitions of the terms used in these docs |
| [`docs/architecture.md`](./docs/architecture.md) | Source tree, dependencies, JSON-opaque flow model, backup-before-write guardrail |
| [`docs/tools.md`](./docs/tools.md) | Catalog of the 44 MCP tools (read / write / action) |
| [`docs/configuration.md`](./docs/configuration.md) | Environment variables and command-line flags |
| [`docs/transports.md`](./docs/transports.md) | stdio and streamable HTTP transports, bearer auth, OAuth 2.1 |
| [`docs/clients.md`](./docs/clients.md) | Per-MCP-client configuration snippets, including [several Node-RED instances](./docs/clients.md#several-node-red-instances) |
| [`docs/troubleshooting.md`](./docs/troubleshooting.md) | Common failure modes and how to recover |
| [`docs/roadmap.md`](./docs/roadmap.md) | Open work, accepted risks, planned versions |

## Safety

Handing an LLM write access to a running automation runtime demands
guardrails. Three are built in:

- Flow documents are treated as opaque JSON — no fixed Go structs,
  no field loss.
- Every operation that mutates the flow configuration takes a backup of the
  full flow configuration first and fails closed if the snapshot cannot be
  written. The palette operations (`install_node`, `uninstall_node`,
  `enable_node`, `disable_node`) and `inject_node` change the installed
  modules or fire a message, not the flow configuration, and take no snapshot.
  The snapshot is structural recovery only: deleted credentials are not
  recoverable from these snapshots. Before deleting or replacing flows,
  arrange an authorized external backup including the encrypted credential
  store and its original keys/configuration; see
  [backup recovery limits and procedure](./docs/tools.md#backup-recovery-limits).
- Wires are validated before the write reaches the runtime; dangling
  wire targets are rejected at the MCP layer.

Tab updates (including granular node edits) preserve editor tab order. They
require the Node-RED Admin API v2 revisioned `/flows` response and deploy with
`Node-RED-Deployment-Type: flows`, backing up the exact deployment base first.
A granular edit is built on that same snapshot: the tab it patches is the tab
the deployment carries, so a change another editor made to a property the edit
does not touch survives the edit.

When the runtime refuses a granular deployment with HTTP 409
`version_mismatch`, nothing was applied, so the edit is recovered rather than
handed back: `add_node`, `update_node`, `delete_node`, `connect_nodes`,
`disable_flow` and `enable_flow` read the flow again, reapply the edit to the
fresh state and redeploy — at most 3 attempts, with a short randomized wait
between them. Under concurrent writes the caller no longer receives a raw 409.
The replay is not blind: if the re-read flow no longer holds the node the edit
was computed from, or that node's content changed, the write stops instead of
overwriting the other editor's value, and answers `another client modified the
flows; retry` (also the answer when the 3 attempts run out), carrying the 409
status and the attempt count. Whole-configuration writes (`update_flow`,
`set_flows`, `restore_backup`) still fail on the first 409.

Read tools retry transport failures up to twice. Mutating tools run once: if
the connection closes without a complete response, the tool reports an
indeterminate outcome and asks you to check the runtime before repeating the
operation, because the action may already have executed.

Run with `--read-only` (or `MCP_READ_ONLY=true`) to advertise only
the 21 read tools and withhold every mutating one at registration.
`inject_node` is also withheld: firing an inject can send a real
command to real hardware.

Full threat model and hardening checklist:
[`SECURITY.md`](./SECURITY.md).

## Development

```bash
go test ./...
go build -o nodered-mcp ./cmd/nodered-mcp
```

Work items live as GitHub Issues. Design decisions and historical
audit reports live under [`docs/`](./docs/). See
[`CONTRIBUTING.md`](./CONTRIBUTING.md) for the workflow.

## License

MIT. See [`LICENSE`](./LICENSE).
