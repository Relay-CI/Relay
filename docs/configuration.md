# Choose the right configuration file

[All documentation](README.md) · [First deployment](getting-started.md)

Relay separates CLI defaults, build instructions, service declarations, and upload exclusions. Start with `relay init`; you do not need to create all four files for a first deployment.

| File in the app folder | What it controls | When you need it |
| --- | --- | --- |
| `.relay.json` | Server URL or socket, credentials, app, environment, branch, and optional directory | Created by `relay init`; used for CLI defaults |
| `relay.config.json` | Framework hints, install/build/start commands, ports, service protocol, and monorepo paths | When automatic detection needs an override, or the app is not an HTTP site |
| `relay.json` | Databases and companion services | When the app needs services alongside it |
| `.relayignore` | Additional paths excluded from file synchronization | When generated or irrelevant files should not be uploaded |

## Connect the CLI: `.relay.json`

Run `relay init` in your app's root folder to create this file. The following example omits credentials; use `relay login` for your server or follow the wizard's authentication prompts.

```json
{
  "url": "https://relay.example.com",
  "app": "my-app",
  "env": "dev",
  "branch": "main"
}
```

Replace the example URL and lane values. Keep tokens private and do not commit a file containing credentials. See the [CLI reference](../relay-client/README.md) for authentication and configuration precedence.

## Change the build: `relay.config.json`

Use this file when the detected framework needs different commands or paths. For example, an app in a monorepo can specify its root and Dockerfile:

```json
{
  "project_root": "apps/api",
  "build_context": "apps/api",
  "dockerfile": "apps/api/Dockerfile",
  "service_port": 3000
}
```

These are illustrative paths and a container port; match them to your project. `service_port` is the port inside the app container. A `host_port` is the port exposed on the server in port mode.

For command overrides, supported fields include `install_cmd`, `build_cmd`, and `start_cmd`. Keep secret values out of build instructions.

### How Relay picks what to build

1. An explicit `dockerfile`, or a `Dockerfile` or `Containerfile` directly in the app root.
2. A buildpack that matches the app root. Set `kind` (for example `"go"`, `"python"` or `"node-next"`) when several match, or to force one.
3. If the repository root has no runnable app, Relay checks `api`, `backend`, `frontend`, `client`, `server`, `web`, `app`, `website`, `web-client`, and every folder under `apps/`, `services/` and `packages/`. One match becomes the app root and its build context. With several matches the deploy fails and lists them; pick one with `"project_root": "apps/api"`.
4. A nested Dockerfile elsewhere in the repository, only if nothing above matched.

Apps that import shared code from outside their folder still need a custom `build_context` and Dockerfile.

Notes for specific stacks:

- **Node:** `npm ci` runs when a lockfile exists, `npm install` otherwise.
- **Go:** Relay builds the `main` package in the module root, a direct subfolder, or `cmd/*`. If several match, set `build_cmd`, for example `CGO_ENABLED=0 go build -o /out/app ./cmd/api`.
- **Static sites:** generated nginx images run as UID 101. Keep a custom `default.conf` listening on `service_port`.

### Non-HTTP services

Set `protocol` to `tcp`, `udp`, `tcp+udp`, `turn` or `worker` to publish raw sockets from the Docker host or run without ports. `host_port` selects the public port:

```json
{ "protocol": "tcp", "service_port": 9000, "host_port": 19000 }
```

For TCP and UDP services, `"zero_downtime": true` puts a Relay-managed proxy in front of the port so deploys do not drop it. `"proxy_protocol": true` passes the client address to the app over TCP, and `"drain_seconds"` (default 60) bounds how long existing connections stay on the old release.

See [direct services](direct-services.md) for security, TURN and rollout behavior.

### Build and runtime images

`build_image` and `run_image` replace the base images a buildpack uses for its build and runtime stages, for example `"build_image": "golang:1.25"`. Use them to pin a version or use a mirror. The image must provide what the buildpack's commands expect.

Station HTTP apps also support `readiness_path` and require a 2xx response when it is configured. Docker apps can also set `replicas` (1–16), `readiness_path` (an HTTP endpoint that returns 2xx), and `volumes` for persistent app mounts. For example, merge `"replicas": 3` and `"readiness_path": "/health"` into the file when your app provides that health endpoint. See [replicas and readiness](scaling-and-operations.md) for rollout behavior and capacity requirements.

## Add a service: `relay.json`

This example declares a RelayDB workload for the project:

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

RelayDB runs PostgreSQL with PgBouncer pooling and injects `DATABASE_URL` into the app. Its data and credentials stay associated with the lane across deployments. Relay backs the data up once a day; see [Backups](../README.md#backups). Also keep copies of `relay.db`, `relaydb.key` and `relay-secret.key`: the keys are needed to recover stored credentials.

See [RelayDB in the main reference](../README.md#relaydb) for profiles and operational limits, and the [agent reference](../relayd/README.md) for companion service behavior.

## Exclude uploads: `.relayignore`

Use this file for project-local exclusions on top of Relay's built-in ignores:

```gitignore
coverage/
tmp/
```

Exclude only files the remote build does not need. If a required source file is absent on the server, check upload filters before changing the build command.

## Store app secrets

Use `relay secrets add` for app environment variables that should not live in committed config. See the [CLI reference](../relay-client/README.md) for the command options. Server environment variables such as `RELAY_DATA_DIR` configure `relayd` itself; they are documented in the [agent reference](../relayd/README.md).
