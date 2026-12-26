# Relay

[Relay](https://relayd.run) · [Get started](https://relayd.run/get-started) · [Documentation](https://relayd.run/docs)

Self-hosted deployment platform — sync changed files, auto-detect buildpacks, roll out containers. No GitHub Actions, no cloud platform required.

| Component     | What it does                                                                 |
| ------------- | ---------------------------------------------------------------------------- |
| **`relay`**   | Node.js CLI — deploy from any machine                                        |
| **`relayd`**  | Go agent — runs on your server, builds images, manages containers            |
| **`station`** | Experimental runtime for building and running apps on Linux and WSL2        |

---

## Start here

New to Relay? Read the [first deployment guide](https://relayd.run/get-started). It separates the commands you run on the server from those you run in your app folder.

- [Documentation index](https://relayd.run/docs): choose a guide by task.
- [Configuration files](https://relayd.run/docs#config-model): understand `.relay.json`, `relay.config.json`, `relay.json`, and `.relayignore`.
- [Troubleshooting](https://relayd.run/docs#troubleshooting): connection, build, routing, and login checks.
- [CLI reference](https://relayd.run/docs/cli) and [agent reference](https://relayd.run/docs/agent): detailed commands and server settings.
- [Station performance](docs/station-performance.md) covers cold builds, rebuilds and launch times.
- [Repository guides](docs/README.md) and [site development](site/README.md) are available locally.

A **lane** is an isolated deployment target identified by project, environment, and branch. For example, `my-app / staging / main` and `my-app / prod / main` are separate lanes.

## Install

### CLI

```bash
npm install -g @relay-org/relay
```

### Agent binaries (on your server)

```bash
relay agent install
```

Auto-detects your platform (Linux amd64/arm64, Windows) and downloads `relayd` plus the optional `station` runtime from the latest GitHub Release into `~/.relay/bin/`. No Go required.

Add `~/.relay/bin` to your PATH — the command prints the exact line for your shell.

---

## Quick Start

**1. Start the agent on your server**

```bash
relayd
```

For Linux production (keeps running after SSH closes and restarts on reboot):

```bash
sudo relayd service install --user relay --group relay --data-dir /var/lib/relayd
```

On first run with no user accounts configured, open `http://<server>:8080` — the dashboard walks you through creating the first owner account. If you prefer a static token instead, set `RELAY_TOKEN` and the browser will prompt for it.

**2. Init your project** (run inside your app folder)

```bash
relay init
```

Walks through server URL, token or login, app name, env, and branch. Writes `.relay.json`.

**3. Deploy**

```bash
relay deploy --stream
```

Relay detects your buildpack, syncs only changed files, builds a container, and does a zero-downtime rollout. Each deploy gets a sequential build number (`#1`, `#2`, …) visible in the dashboard.

---

## MCP Server

Use Relay from MCP-aware AI tools (Cursor, Claude Desktop, VS Code Copilot):

```bash
npx -y @relay-org/relay-mcp
```

Config examples and tool list:

- [relay-mcp README](relay-mcp/README.md)

---

## Commands

```
relay init                         Interactive setup → writes .relay.json
relay deploy [--stream]            Sync + build + rollout
relay pull                         Download server workspace to local directory
relay status                       Latest deploy status
relay logs                         Stream the running app's logs
relay logs <id>                    Stream build logs
relay list                         Recent deploys
relay projects                     All projects and environments
relay rollback                     Roll back to previous image
relay start / stop / restart       Control a running container
relay secrets list/add/rm          Manage app secrets
relay login                        Browser-based login → saves bearer token
relay logout                       Clear saved session token
relay plugin list/search           Inspect the server-side plugin catalog
relay plugin install/remove        Install or remove local plugin JSON
relay plugin install-url           Install a remote plugin over HTTPS with optional SHA256 pin
relay version                      Show relay/relayd/station versions
relay doctor                       Check agent connectivity, Docker, DNS, TLS, and socket state
relay agent install [--version v]  Download relayd + station binaries
relay agent update [--beta]        Update relayd + station to latest release or beta
relay db backup/backups/restore    Back up and restore PostgreSQL
relay agent status                 Show installed/latest versions and outdated status
```

---

## TCP, UDP, TURN and workers

On an updated Docker agent, use a public lane to publish a service directly on the host. Relay keeps the management API on HTTPS. Direct ports bypass HTTP authentication and TLS termination. By default a deploy briefly interrupts connections; set `"zero_downtime": true` for TCP and UDP services to hand over without dropping the port. Use `--switch-mode` to move an existing lane between HTTP and these modes.

```sh
relay deploy --protocol tcp --service-port 9000 --host-port 19000
relay deploy --protocol udp --service-port 9200
relay deploy --protocol tcp+udp --service-port 9200
relay deploy --protocol worker
```

Run these commands in separate projects. For a standalone TURN server, use `{"kind":"coturn","protocol":"turn"}` in `relay.config.json` and configure `TURN_HOST`, `TURN_EXTERNAL_IP` and `TURN_SECRET`. [Service examples and TURN configuration](examples/README.md).

## Buildpacks

Relay auto-detects your framework:

`next-standalone` · `node-next` · `sveltekit` · `remix` (and React Router) · `node-vite` · `expo-web` · `nuxt` · `php` (Laravel) · `sprint-ui` · `bun` · `node-generic` · `go` · `dotnet` · `python` (Django/Flask/FastAPI) · `ruby` (Rails/Rack) · `java` (Maven/Gradle, Spring Boot-friendly) · `rust` · `c-cpp` · `wasm-static` · `static`

`coturn` is opt-in only: set `"kind": "coturn"` with `"protocol": "turn"`.

Add more without rebuilding `relayd` — see [Server-Side Buildpack Plugins](#server-side-buildpack-plugins).

---

## Config

| File                | Purpose                                                     |
| ------------------- | ----------------------------------------------------------- |
| `.relay.json`       | CLI connection defaults — url, token, app, env, branch      |
| `relay.config.json` | Build command overrides — install_cmd, build_cmd, start_cmd |
| `relay.json` | Databases and companion services for the app lane |
| `.relayignore` | Additional paths to exclude from file synchronization |

Common flags (all commands): `--url` `--token` `--app` `--env` `--branch` `--dir` `--host-port` `--mode port|traefik` `--public-host`

Supported lanes: `preview`, `dev`, `staging`, `prod`

---

## RelayDB

RelayDB is Relay's production-oriented PostgreSQL companion. It provisions a
PostgreSQL 17 primary plus PgBouncer transaction pooling on the lane's private
network, generates a unique encrypted credential, waits for both containers to
be ready, and injects `DATABASE_URL` into the app.

Create `relay.json` in the app repository:

```json
{
  "project": "my-app",
  "services": [
    {
      "name": "db",
      "type": "relaydb",
      "profile": "auto"
    }
  ]
}
```

Profiles are `auto`, `starter` (512 MB), `balanced` (2 GB), and `throughput`
(8 GB). `auto` selects conservatively from host memory. The database volume and
credential are stable across deploys and container replacement. Back up
`relay.db`, `relaydb.key` and `relay-secret.key`; losing `relaydb.key` makes
stored RelayDB credentials unrecoverable.

### Backups

Relay backs up every running RelayDB and `postgres` service on the Docker engine once a day and keeps the newest seven. Archives are `pg_dump` files in `backups/` inside the data directory.

```bash
relay db backup   --app my-app --env prod --branch main                # back up now
relay db backups  --app my-app --env prod --branch main                # list, with IDs
relay db download <id> --app my-app --env prod --branch main           # copy to this computer
relay db restore  <id> --app my-app --env prod --branch main           # replace the data
```

A restore first saves the current data as a new backup. It loads the archive into a separate database and switches only after that succeeded, so a failed restore changes nothing. Open connections close once during the switch, and deploys of the lane wait. Settings made with `ALTER DATABASE ... SET` are not part of a backup.

| Setting | Default | Meaning |
| --- | --- | --- |
| `RELAY_BACKUP_INTERVAL_HOURS` | `24` | Hours between scheduled backups. `0` turns them off |
| `RELAY_BACKUP_KEEP` | `7` | Backups kept per database, counted separately for scheduled, manual and pre-restore ones |
| `RELAY_BACKUP_DIR` | `backups` in the data directory | Where archives are written |

By default the archives are on the same disk as the database. Point `RELAY_BACKUP_DIR` at another disk, or copy the archives elsewhere, to survive a disk failure. Backups of a deleted lane stay in that directory until you remove them. `relay doctor` reports a failed backup, and the lane's notification webhooks receive `backup.failed`. MySQL, MongoDB, Redis and databases on Station are not backed up.

RelayDB removes connection setup overhead and gives applications a strong
single-node foundation. Discord- or YouTube-scale deployments still require
application-specific indexes, caching, partitioning, replicas, object storage,
and eventually multiple nodes; no single database setting replaces that work.

---

`relay.config.json` also supports `project_root`, `build_context`, and `dockerfile` for monorepos and custom Docker builds.

## Monorepos And Dockerfiles

Relay now supports monorepo app roots and custom build contexts directly in `relay.config.json`:

```json
{
  "project_root": "apps/api",
  "build_context": "apps/api",
  "dockerfile": "apps/api/Dockerfile",
  "service_port": 3000
}
```

- `project_root` selects the app root inside the repo for detection and generated artifacts.
- `build_context` selects the Docker build context when it differs from the app root.
- `dockerfile` points to a repo-relative Dockerfile or Containerfile.

An explicit `dockerfile` or a Dockerfile or Containerfile directly in the selected app root takes priority. Otherwise Relay tries the app's buildpacks before searching for unrelated nested Dockerfiles. Set `kind` to select a specific buildpack when several match.

For a repository without a runnable root app, Relay checks common folders such as `backend`, `frontend`, `web`, `apps/*`, `packages/*` and `services/*`. A single detected app becomes its own build context. If several apps match, select one with `{"project_root":"apps/api"}`. Apps that need shared dependencies outside that folder may still require a custom build context and Dockerfile.

- npm builds use `npm ci` with a package lock and `npm install` without one. Optional platform dependencies stay enabled.
- Go builds look for a main package in the module root, direct subfolders and `cmd/*`. When several commands match, set `build_cmd` to a command such as `CGO_ENABLED=0 go build -o /out/app ./cmd/api`. Relay can bundle a Go module in `backend/` with a plain `web-client/index.html` and backend migrations.
- Generated nginx images run as UID 101 and use `/tmp` for their PID and temporary files. Keep a custom `default.conf` aligned with `service_port`. Rebuild existing apps after updating the agent to pick up the new runtime.

These same fields are editable in the dashboard under **Settings -> Build**.

---

## Runtime Engines

| Engine      | Best for                                                            |
| ----------- | ------------------------------------------------------------------- |
| **Docker**  | Default and recommended — full feature set on any host              |
| **Station** | Experimental local / WSL2 path — not the default production runtime |

> **⚠️ Use Docker.** Docker is Relay's default engine and the supported path for production, staging, dev, and preview lanes. Station is still experimental; keep it for local or WSL2 testing until a stable release is announced.

Switch per app in the dashboard under **Settings → Routing**.
Docker supports canary traffic assessment. Station is intentionally explicit:
it rejects a canary split below 100% rather than silently applying different
semantics.

### Application readiness

Relay's default check confirms that the process accepts HTTP, preserving
compatibility with existing apps. Lanes can opt into an application
readiness gate in `relay.config.json`; Relay requires HTTP 2xx from this path
before moving traffic:

```json
{ "readiness_path": "/healthz" }
```

The value must be an absolute path without a query string. Docker and Station
both support it.

### Session-based deployment handoff

Select **Rolling** in **Settings → Runtime / Routing** before deploying. Relay
assigns each visitor an opaque, HttpOnly session cookie and injects a small
heartbeat script into ordinary HTML responses. When a new version is ready,
visitors with an active session remain on their old slot across refreshes and
API calls; new visitors go to the new slot immediately. Every tab can renew
the same visitor session. An open upload or streaming request also renews
presence and keeps the old container in use until the request finishes.

Configure `RELAY_SESSION_IDLE_SECONDS` (default 180, minimum 15) for missed
heartbeats and `RELAY_SESSION_MAX_DRAIN_SECONDS` (default 3600, minimum 30)
for the maximum time new requests may continue reaching the old slot. At the
maximum, Relay expires remaining old sessions and routes their next request
to the new version. It still waits for active requests to finish before
removing the old container. Relay resumes pending drains after a restart.
Since each lane has two slots, a further deploy waits until the prior version
has drained. The existing Blue/Green edge policy and canary controls are
unchanged.

Relay coalesces short bursts of heartbeat writes while retaining a durable
presence lease, reducing SQLite pressure without expiring an active visitor
early. Each route change also records a recoverable Lane rollout intent before
traffic moves; if Relay stops during that transition, it reconciles the route
and durable Lane State on startup.

HTML responses with restrictive Content Security Policies should allow the
same-origin `/__relay/presence.js` script, or include it in the site layout.
Relay preserves the site's Content Security Policy. Responses larger than
4 MiB are not rewritten; sites serving such HTML should include the script
themselves. The presence endpoint is `/__relay/presence`.

### Replicas and load balancing

A Docker lane can run several identical containers per release. Every
replica joins the lane network under one pool alias; the lane's edge proxy
round-robins across them and retries the next replica (up to 3 tries) when one
refuses a connection or returns 502/503/504, so a crashed or restarting
container no longer becomes a visitor-facing error. Requests that already
streamed a body upstream are never retried.

```bash
relay scale 3                    # zero-downtime: new pool starts, passes readiness, then takes traffic
relay deploy prod --replicas 4   # or set it on any deploy
```

`relay.config.json` accepts `"replicas": 3`. Replicas also let single-threaded
runtimes (Node, Python, Ruby) use more than one CPU core. Each replica gets its
own memory cap, and the host-wide default cap is divided across all running
replicas so scaling up never overcommits a small server. Scaling redeploys the
current image without changing the lane's rollback target.

### Production variants (A/B experiments)

Variants run extra builds of a production lane *alongside* the live release
(the "control") and serve each one to a weighted share of new visitors. This
is separate from lanes and from blue/green: normal deploys keep updating the
control, and variants are untouched by them.

```bash
relay deploy prod --variant checkout-v2 --weight 10   # 10% of new visitors
relay variants                                        # visitors, page views, 5xx rate, p95, feedback per variant
relay variants weight checkout-v2 50
relay variants promote checkout-v2                    # becomes the live release (blue/green), then retires
relay variants rm checkout-v2                         # its visitors fall back to the control
relay variants reshuffle                              # reassign everyone under the current weights
```

How assignment works: a visitor's first request is bucketed by a hash of
client IP and user agent (so every parallel request of that first page load
gets the same build), then pinned with a cookie, so a visitor keeps seeing one
version across refreshes. `?__relay_variant=<name>` previews any variant;
a weight of `0` makes a variant preview-only. Your app receives an
`X-Relay-Variant` request header (always set by the edge, so it can't be
spoofed) and a `RELAY_VARIANT` env var.

Collect feedback from any page; Relay files it under the variant that visitor
is actually being served:

```js
fetch("/__relay/feedback", {
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ vote: "up", rating: 5, comment: "Love the new layout", page: location.pathname }),
});
```

`vote` is `"up"`/`"down"`, `rating` is 1-5 and `comment` is free text (each
optional, max 10 per minute per visitor). Results are on the **Variants** page.
Variants require the Docker engine and the Edge traffic mode. Assets whose
content differs between variants but whose URL doesn't (e.g. an unhashed
`/logo.png`) may be cached by a CDN in front of Relay; hashed build assets
(Next.js, Vite) are unaffected.

---

## Auth

Relay supports two auth modes:

### User accounts (recommended)

On first run with an empty `users` table, the dashboard prompts for setup. Create the first **owner** account, then add additional users from **Server → User Management**.

| Role       | Can deploy | Can manage secrets | Can manage users |
| ---------- | ---------- | ------------------ | ---------------- |
| `owner`    | ✓          | ✓                  | ✓                |
| `deployer` | ✓          | ✓                  | —                |
| `viewer`   | —          | —                  | —                |

Use `relay login --url https://your-relay-server.example` for browser-based CLI auth. Sessions are saved in `~/.relay-state.json` keyed by server URL, so logging into another Relay server does not replace the first session. Each project stores its own server URL in its repository-local `.relay.json`.

### Legacy token mode

If `RELAY_TOKEN` is set (or `data/token.txt` exists) and no users have been created, the server operates in legacy single-token mode. All existing setups continue to work unchanged.

Every request to `relayd` must include your token:

```
X-Relay-Token: <token>
Authorization: Bearer <token>
```

The web dashboard uses an HttpOnly session cookie after login.

---

## Build Tracking

Every deploy is assigned a sequential **build number** per app (`#1`, `#2`, …). The dashboard shows:

- **Build number** — `#42` in the deployment list header
- **Deployed by** — the username who triggered each deploy (for sync/CLI deploys)
- **Commit message** — first line of the git commit message (for webhook-triggered deploys)

### Deploy notifications

Add webhook URLs under **Settings** for a lane, one per line. Slack and Discord webhook URLs receive a readable message. Every other URL receives JSON with `event`, `text`, and the `deploy` or `backup`. Events are `deploy.queued`, `deploy.started`, `deploy.succeeded`, `deploy.failed` and `backup.failed`.

Relay tries up to three times, about 2 and 10 seconds apart, when a receiver is unreachable or answers with 408, 429 or 5xx. `X-Relay-Delivery` stays the same across attempts, so use it to ignore duplicates.

To verify a JSON notification, compute HMAC-SHA256 over `X-Relay-Timestamp`, a dot and the raw body, and compare it with `X-Relay-Signature-256`. The key is `notification_signing_secret` in `GET /api/apps/config` for the lane, visible to deployers and owners. It changes if the Relay secret key changes.

```js
const expected = "sha256=" + crypto.createHmac("sha256", secret).update(`${timestamp}.${rawBody}`).digest("hex");
```

### Notify users when a new release is live

Browser apps on a public Relay lane can poll the update endpoint without exposing an admin token. The returned `version` is opaque: it does not reveal the image tag, repository, or commit.

```js
const endpoint = "https://relay.example.com/api/public/update?app=my-app&env=prod&branch=main";
let loadedVersion = sessionStorage.getItem("relay-version") || "";

async function checkForUpdate() {
  const url = `${endpoint}&current=${encodeURIComponent(loadedVersion)}`;
  const status = await fetch(url, { cache: "no-store" }).then((response) => response.json());
  if (!loadedVersion) {
    loadedVersion = status.version;
    sessionStorage.setItem("relay-version", loadedVersion);
  } else if (status.refresh_recommended) {
    showRefreshBanner();
  }
}

checkForUpdate();
setInterval(checkForUpdate, 30_000);
```

Protected lanes keep their configured Relay login, signed-link, or IP-allowlist policy. The endpoint returns `poll_after_seconds` so clients can honor the server-recommended interval.

---

## GitHub Delivery Workflow

Relay can own the complete branch-to-production path without a separate GitHub Actions workflow:

`Connect GitHub -> push branch -> HTTPS preview -> merge -> production deploy -> health watch -> instant rollback`

Before connecting, configure a public HTTPS dashboard hostname in **Server Settings** (or with `RELAY_DASHBOARD_HOST`). Relay will not persist a GitHub credential unless secret encryption is enabled.

In **Dashboard -> GitHub**, choose **Create GitHub App**. Enter an organization name if the repositories are organization-owned, or leave it empty for your personal account. Relay uses GitHub's manifest flow to create a private App owned by that account with only these repository permissions:

- **Contents: read** to clone the selected repository
- **Checks: write** to publish build, preview, health, and production results

After registration, install the App and select exactly which repositories Relay may access. Relay generates repository-scoped installation tokens on demand, keeps them only in memory, and renews them before GitHub's one-hour expiry. Non-production branch pushes create isolated preview lanes and publish the HTTPS route and log link through a GitHub Check Run. A push to the configured production branch—normally GitHub's push after a pull request merge—starts the production rollout. Relay reports build and rollout failures back to GitHub, monitors production health, automatically restores the previous slot when a canary fails, and exposes the same immediate rollback control in the GitHub dashboard page.

The App private key and webhook secret are encrypted in SQLite. Webhook deliveries are signature-verified and idempotent. Removing or suspending an installation immediately blocks new GitHub deploys without deleting existing Relay lanes. Fine-grained personal tokens and manually configured push webhooks remain supported for existing installations.

---

The dashboard also exposes a manual deploy flow with a target lane picker. You can redeploy from the saved server workspace for another lane, or trigger from the saved `repo_url` and branch without opening a shell.

---

## Admin Operations

Owner accounts now get an **Operations** tab in the admin UI. It refreshes every
10 seconds and aggregates:

- live CPU and memory usage (every replica and variant container)
- runtime storage usage
- the last 15 minutes of traffic per lane: requests per minute, 5xx rate, p95 latency
- per-app and per-lane container breakdowns
- latest deploy versus previous deploy deltas for build duration, request volume, bandwidth, and server error rate

Traffic comes from each lane's edge proxy log, so it covers every request —
including port-mode lanes and sites fronted directly by Cloudflare, which the
global Caddy proxy never sees. The **Analytics** page shows visitors (a
cookieless, daily-rotating hash), page views, latency percentiles, top pages,
referrers, countries (from Cloudflare's `CF-IPCountry` when present), paths
returning 5xx, and a per-variant breakdown. Rows older than
`RELAY_ANALYTICS_RETENTION_DAYS` (default 35) are pruned.

Current limitation: live usage metrics are available for Docker-backed lanes. Station lanes show state, but not fake resource telemetry.

---

## Secrets Encryption at Rest

App secrets, git tokens and GitHub credentials in `relay.db` are always encrypted with AES-256-GCM. On first start Relay generates a key in `relay-secret.key` in the data directory. To supply your own, set it in the environment:

```bash
RELAY_SECRET_KEY="your-strong-passphrase" relayd
```

The environment takes precedence over the file. A key set in **Dashboard -> Server Settings -> Security** is written to the file, and can only change while nothing is encrypted yet.

**Back up `relay-secret.key` separately from `relay.db`.** Without the key the stored secrets cannot be recovered. If it is missing or wrong, Relay does not save secrets, and starts and deploys that need them stop with an error. `relay doctor` shows how many values are affected.

Owners can download app secrets as a `.env` file under **Server -> Security -> Export app secrets**, for all apps or one lane. The file is not encrypted. Each export is recorded as `secret.export` in the audit log. To move a lane, paste its part into **Paste Raw .env** in the settings of the other lane.

When you update from v0.1.148 or older, Relay encrypts values that were stored as plain text and moves a key saved in the dashboard out of `relay.db`. Copies of the old database still contain them.

---

## Audit Log

Every significant action is recorded in `relay.db` and exposed at `GET /api/audit`:

| Action           | Trigger                           |
| ---------------- | --------------------------------- |
| `deploy.trigger` | CLI deploy or GitHub webhook push |
| `secret.set`     | Secret created or updated         |
| `secret.export`  | Owner downloaded app secrets      |
| `user.create`    | New user account created          |
| `user.delete`    | User account removed              |
| `user.role`      | User role changed                 |

The **Server → Audit log** panel in the dashboard shows the last 100 entries with actor, target, and timestamp.

---

## Server-Side Buildpack Plugins

Extend framework support without rebuilding `relayd`:

```bash
# Enable mutations on the server first:
RELAY_ENABLE_PLUGIN_MUTATIONS=true relayd

# Install a plugin from any client:
relay plugin install plugins/astro-static.json
relay plugin search astro
relay plugin install-url https://example.com/plugins/astro-static.json --sha256 <hex>

relay plugin list
relay plugin remove astro-static
```

Remote plugin install is intentionally narrower now:

- HTTPS only
- optional SHA256 pin for downloaded plugin JSON
- owner-only mutation endpoints
- plugin mutations can stay disabled outside admin windows

Owners can also browse, install, and remove plugins from the dashboard admin UI, including install-from-file, install-from-URL, paste-JSON, and catalog search.

Sample: [`plugins/astro-static.json`](plugins/astro-static.json)

---

## Production Checklist

- Put `relayd` behind TLS + a reverse proxy (nginx, Caddy, Traefik)
- Create an owner account through the dashboard on first boot (or set `RELAY_TOKEN` for legacy mode)
- Back up `relay-secret.key`, or set your own `RELAY_SECRET_KEY`. Keep it apart from copies of `relay.db`
- Copy database backups to another machine or disk (`RELAY_BACKUP_DIR`)
- Set `RELAY_CORS_ORIGINS` to your domain allowlist
- Set `RELAY_ENABLE_PLUGIN_MUTATIONS=false` unless actively managing plugins
- Persist `RELAY_DATA_DIR` on a durable volume and back it up
- `relayd` creates `relay.db`, `relaydb.key`, `relay-secret.key`, `backups/`, `logs/`, and `token.txt` inside `RELAY_DATA_DIR` (defaults to `./data`)
- Review the Audit Log in the dashboard regularly — especially after onboarding new team members

---

## Repo Layout

```
relay-client/   Node.js CLI (relay)
relayd/         Go agent (relayd) — HTTP API, dashboard, builds, orchestration
relayd/admin/   Dashboard source (Preact, Vite), built into relayd/ui
station/        Experimental Go runtime (station) — snapshot engine for local / WSL2 workflows
plugins/        Sample buildpack plugins
smoke-apps/     Framework smoke test fixtures
docs/           Roadmap and release notes
```

---

## Docs

- [Contributing](CONTRIBUTING.md)
- [Release & versioning](docs/release-versioning.md)
- [Extensibility roadmap](docs/extensibility-roadmap.md)
- [Agent docs](relayd/README.md)
- [CLI docs](relay-client/README.md)
- [MCP server docs](relay-mcp/README.md)

---

## License

MIT — see [LICENSE](LICENSE).
