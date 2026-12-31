# relay — Relay CLI

[Relay](https://relayd.run) · [CLI reference](https://relayd.run/docs/cli) · [All docs](https://relayd.run/docs)

[![npm](https://img.shields.io/npm/v/@relay-org/relay)](https://www.npmjs.com/package/@relay-org/relay)
[![license](https://img.shields.io/npm/l/@relay-org/relay)](LICENSE)

Zero-dependency Node 18+ CLI for the [Relay](https://github.com/Relay-CI/Relay) self-hosted deployment platform.

## TCP, UDP, TURN and workers

On an updated Docker agent, use a public lane to publish a service directly on the host. Relay keeps the management API on HTTPS. Direct ports bypass HTTP authentication and TLS termination. By default a deploy briefly interrupts connections; set `"zero_downtime": true` in `relay.config.json` for TCP and UDP services to hand over without dropping the port.

```sh
relay deploy --protocol tcp --service-port 9000 --host-port 19000
relay deploy --protocol udp --service-port 9200
relay deploy --protocol tcp+udp --service-port 9200
relay deploy --protocol worker
```

To move an existing lane between HTTP and one of these modes, add `--switch-mode`. Relay stops the lane's app containers, removes its HTTP hostnames and deploys in the new mode. In a terminal, `relay deploy` offers to do this when it is needed.

Run these commands in separate projects. For a standalone TURN server, use `{"kind":"coturn","protocol":"turn"}` in `relay.config.json` and configure `TURN_HOST`, `TURN_EXTERNAL_IP` and `TURN_SECRET`. [Service examples and TURN configuration](https://github.com/Relay-CI/Relay/tree/main/examples).

## Login and public hostnames

Run `relay login admin.example.com` to sign in over HTTPS. Use `--no-browser` to open the printed link manually. The browser returns a one-time code to a temporary HTTP listener on 127.0.0.1. Local Unix sockets remain available with `--socket`.

Run `relay deploy --hostname app.example.com` to request an HTTPS route. Point the hostname at your Relay proxy first. In a terminal, plain `relay deploy` asks for the hostname. Press Enter to keep the existing route or use automatic routing. CI, piped input and `--no-prompt` skip the hostname question. The existing `--public-host` flag is also accepted.


- Syncs only changed files (sha256 diff)
- Auto-detects buildpacks (Node, Go, Python, Rust, .NET, Java, C/C++, WASM, static)
- Streams build + deploy logs in real time
- Downloads `relayd` plus the optional `station` runtime automatically

## Requirements

- Node **18+**
- A running `relayd` agent + token
- Works on Windows / macOS / Linux

## Install

```bash
npm install -g @relay-org/relay
```

## Quick Start

```bash
# 1. Download and install the agent binaries (one-time)
relay agent install

# 2. Start the agent on your server
relayd

# 3. Init your project (writes .relay.json)
relay init

# 4. Deploy
relay deploy --stream
```

> **⚠️ Engine selection:** when `relay init` asks which engine to use, choose **docker**. Docker is Relay's default engine and the supported path for production lanes. Station is still experimental — keep it as a secondary local/WSL workflow until a stable release is announced.

## Commands

```
relay init                         Interactive setup → writes .relay.json
relay deploy [--stream]            Sync + build + rollout
relay cancel <deploy-id>           Request cancellation of a running build
relay status                       Latest deploy status
relay logs                         Stream the running app's logs
relay logs <id>                    Stream build logs
relay list [--limit n]             Recent deploys (default 20)
relay projects                     All projects and environments
relay scale <1-16>                 Resize a Docker lane's replica pool
relay deploy --replicas <n>        Choose replicas for a release
relay deploy --variant <name> --weight <percent>
                                   Deploy a variant beside control
relay variants list/feedback       Read variant metrics and visitor feedback
relay variants weight <name> <n>  Set the share of new visitors
relay variants promote <name>     Make a variant the normal release
relay variants rm <name>          Remove a variant; visitors return to control
relay variants reshuffle          Reset visitor assignments
relay login --url <server>         Save a browser login for one server
relay logout                       Clear the current server's saved login
relay rollback                     Roll back to previous image
relay rollback --from-env staging [--from-branch main]
                                   Deploy another lane's current image here
relay start / stop / restart       Control a running container
relay secrets list/add/rm          Manage app secrets
relay secrets add --key K --value V
relay db status/logs/restart [--name svc]
                                   Inspect database companions
relay db backup [--name svc]       Back up a PostgreSQL companion now
relay db backups                   List backups
relay db restore <id>              Replace the data with a backup
relay db download <id> [--out f]   Save a backup to this computer
relay db delete-backup <id>        Delete a backup
relay plugin list/search           Inspect the server-side plugin catalog
relay plugin install/remove        Install or remove local plugin JSON
relay plugin install-url           Install a remote plugin over HTTPS with optional SHA256 pin
relay version                      Show relay/relayd/station versions
relay doctor                       Check agent connectivity, Docker, DNS, TLS, and socket state
relay agent install [--version v]  Download relayd and the optional station runtime
relay agent update                 Update relayd + station to latest release
relay agent status                 Show installed/latest versions and outdated status
```

## Usage

### Variants, replicas, and readiness

Variants require a running Docker lane in edge traffic mode. Replica counts range from 1 to 16 on the same host. Use explicit `--app`, `--env`, and `--branch` flags when operating a production lane.

```sh
relay deploy --app my-app --env prod --branch main --variant checkout --weight 10
relay variants list --app my-app --env prod --branch main --period 24h
relay scale 3 --app my-app --env prod --branch main
```

Variant weights affect new assignments; a cookie preserves existing assignments. The control gets the share left over after running variant weights. Promoting a variant queues an image deployment and retires the variant after success. Creating another variant or scaling adds app containers, not database replicas or new servers.

Set `replicas` and `readiness_path` in `relay.config.json` to keep those deployment settings in source. A configured readiness endpoint must return HTTP 2xx from each replacement replica before traffic switches.

See [variants and feedback](../docs/variants.md) and [scaling and operations](../docs/scaling-and-operations.md) for the full workflows, limits, and API/MCP equivalents.

### `deploy`

```bash
relay deploy --stream
```

With explicit flags (overrides `.relay.json`):

```bash
relay deploy \
  --url https://relay.example.com \
  --token YOURTOKEN \
  --app myapp \
  --env preview \
  --branch main \
  --dir . \
  --mode port \
  --host-port 3001 \
  --service-port 3000 \
  --public-host "" \
  --stream
```

#### Optional overrides

These override defaults from config files / agent buildpacks:

- `--install-cmd "npm ci"`
- `--build-cmd "npm run build"`
- `--start-cmd "npm start"`
- `--service-port 3000`

### `init`

```bash
relay init
# or with flags:
relay init --url https://relay.example.com --token YOURTOKEN --app myapp --env preview
```

### `start` / `stop` / `restart`

```bash
relay restart --app myapp --env preview --branch main
```

### `plugin list / search / install / install-url / remove`

```bash
relay plugin list
relay plugin search astro
relay plugin install ./plugins/astro-static.json
relay plugin install-url https://example.com/plugins/astro-static.json --sha256 <hex>
relay plugin remove astro-static
```

> Plugin install and remove require `RELAY_ENABLE_PLUGIN_MUTATIONS=true` on the agent. Remote installs are HTTPS-only, and `--sha256` lets you pin the exact plugin JSON you expect.

### `agent install`

Downloads the correct `relayd` bundle for your platform from GitHub Releases, including the experimental `station` runtime when available:

```bash
relay agent install           # latest
relay agent install --version v0.1.7
relay agent install --beta    # newest beta, for testing
```

If this machine runs relayd as a systemd service, the files the service runs are replaced, and the command to restart it is printed. Otherwise they go to `~/.relay/bin/`. `--dir` or `RELAY_BIN_DIR` choose another place.

### `agent update`

Checks GitHub Releases, compares with your installed `.relay-version`, and downloads the latest OS-specific archive only when you are behind:

```bash
relay agent update
relay agent update --beta     # move to the newest beta
```

A beta stays installed until a newer stable release exists. The CLI has the same channel: `npm install -g @relay-org/relay@beta`.

### `version`

Shows component versions in one place:

- relay CLI version
- installed agent version + latest release
- binary-reported `relayd --version` and `station --version`
- server-reported versions from `/api/version` when the agent is reachable

### `doctor`

Runs local and server-side checks for the common setup failures:

- local agent binaries
- local socket access when using `--socket`
- local Docker reachability on same-machine installs
- agent health and server version
- server-side checks for data dir, secrets key, Docker, Caddy, ACME, DNS, TLS, and webhook URL

```bash
relay doctor
```

## Flags

| Flag             | Required | Example                                | Notes                                                   |
| ---------------- | -------: | -------------------------------------- | ------------------------------------------------------- |
| `--url`          |  usually | `https://127.0.0.1:8080`                | Relay Agent base URL                                    |
| `--token`        |      yes | `abcd...`                              | X-Relay-Token / Bearer auth                             |
| `--app`          |      yes | `moneypasar`                           | Workspace key                                           |
| `--env`          |      yes | `preview`, `dev`, `staging`, or `prod` | Determines the lane policy used by the agent            |
| `--branch`       |      yes | `main`                                 | Included in workspace key                               |
| `--dir`          |      yes | `.`                                    | Local folder to deploy                                  |
| `--engine`       |       no | `station`                              | Overrides the dashboard engine. Plain `relay deploy` uses local engine settings only for new lanes. |
| `--mode`         |       no | `port`                                 | HTTP routing: `port` or `traefik`                       |
| `--protocol`     |       no | `tcp`                                  | Non-HTTP service: `tcp`, `udp`, `tcp+udp`, `turn`, `worker` |
| `--switch-mode`  |       no |                                        | Stop the lane and clear HTTP hostnames to change mode   |
| `--host-port`    |       no | `3001`                                 | Public port on the server                               |
| `--service-port` |       no | `3000`                                 | Port the app listens on inside the container            |
| `--hostname`     |       no | `app.example.com`                      | Public HTTPS hostname (alias `--public-host`)           |
| `--stream`       |       no | `true`                                 | Stream logs via SSE (the default)                       |
| `--no-stream`    |       no |                                        | Print the deploy or log ID without streaming            |
| `--limit`        |       no | `50`                                   | `relay list`: maximum rows                              |
| `--from-env`     |       no | `staging`                              | `relay rollback`: copy the image from this environment  |
| `--from-branch`  |       no | `main`                                 | `relay rollback`: copy the image from this branch       |
| `--key`, `--value` |     no | `API_KEY`, `...`                       | `relay secrets add` / `rm`                              |
| `--name`         |       no | `db`                                   | `relay db logs` / `restart` / `backup`: companion service name |
| `--target`       |       no | `db`                                   | `relay logs`: a service, proxy or replica instead of the app |
| `--tail`         |       no | `500`                                  | `relay logs` / `relay db logs`: lines to start with (default 200) |
| `--out`          |       no | `prod.dump`                            | `relay db download`: file to write                      |
| `--yes`          |       no |                                        | Skip the confirmation of `db restore`, `db delete-backup` and `lane delete` |
| `--beta`         |       no |                                        | `relay agent install` / `update`: use the beta channel  |
| `--help`         |       no |                                        | `relay station` / `bench`: list the subcommands         |

## Config resolution order

The CLI merges settings in this order (highest priority first):

1. CLI flags (`--token`, `--app`, etc.)
2. Local `.relay.json` (created by `init`)
3. The saved login for that exact server URL in `~/.relay-state.json`
4. Environment variables (`RELAY_URL`, `RELAY_TOKEN`, `RELAY_APP`, `RELAY_ENV`, `RELAY_BRANCH`)
5. Fallback defaults (`url=https://127.0.0.1:8080`, `env=preview`, `branch=main`, `dir=.`)

`.relay.json` lookup stops at the current Git repository root, so a config in your home directory or another repository cannot silently select the deployment server. When `--dir` is supplied, Relay loads connection settings from that directory rather than the shell's current directory.

`relay.config.json` contains build hints and optional monorepo layout. `relay.json` is reserved for project companion services such as Postgres and Redis. Neither file selects the CLI server.

### Multiple servers

Log in once to each server; credentials are stored separately by normalized server URL:

```bash
relay login --url https://relay-a.example.com
relay login --url https://relay-b.example.com
```

Then run `relay init --url https://relay-a.example.com` or `relay init --url https://relay-b.example.com` in each project. The project `.relay.json` stores the server URL, while the bearer token remains in the per-user state file.

### Monorepo build layout

`relay.config.json` can also steer where Relay builds from inside a larger repo:

```json
{
  "project_root": "apps/web",
  "build_context": "apps/web",
  "dockerfile": "apps/web/Dockerfile"
}
```

- `project_root` selects the repo-relative app root for detection and generated assets.
- `build_context` selects the Docker build context when it differs from the app root.
- `dockerfile` points to a repo-relative Dockerfile or Containerfile.

If `dockerfile` is omitted, Relay can auto-detect root or nested Dockerfiles under the selected roots before it falls back to buildpack detection.

## What gets uploaded

The CLI walks files under `--dir` and ignores common heavy/build output folders (must match the agent’s ignore list):

- `node_modules`, `.git`, `.next`, `dist`, `.turbo`, `coverage`, `.relay`, `cache`, `bin`, `obj`, `target`

It sends a manifest containing `{path, size, mtime, sha256}` and uploads only the files the agent requests.

Add a project-level `.relayignore` file when you want to exclude extra local files or directories from sync. Relay also reuses cached file hashes when size and mtime are unchanged, so repeat deploys do not re-hash the entire workspace.

The CLI also stores a local workspace fingerprint. If the server workspace changed but your local repo changed too, Relay can proceed with the newer local content instead of immediately forcing a `relay pull` or `--force` retry.

## Security notes

- Treat the Relay token like a password. Don’t commit it.
- By default, the agent may be configured with permissive CORS and broad local access—keep the agent bound to `127.0.0.1` unless you’ve hardened it behind a proxy.

## Troubleshooting

### “Missing --token / --app”

Run `init` or provide the flags:

```bash
node relay-deploy.js init --url https://relay.example.com --token YOURTOKEN --app myapp --env preview --branch main --dir .
```

### Upload is slow on big repos

Right now the manifest computes sha256 for every file. Later on will improve.

## License

Copyright 2026 babymonie

Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated documentation files (the “Software”), to deal in the Software without restriction, including without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED “AS IS”, WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

## Application stacks

Use `relay stack plan` to check a `relay.stack.json` file and `relay stack deploy` to deploy in dependency order. See the [stack guide](https://github.com/Relay-CI/Relay/blob/main/docs/stacks.md). HTTP lanes ask for a hostname on first deployment. Use `--hostname app.example.com` to change it later.
