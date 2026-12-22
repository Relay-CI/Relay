# Replicas, resources, and operations

[All documentation](README.md) · [Variants and feedback](variants.md)

## Scale a lane

Run in your app folder:

```sh
relay scale 3 --app my-app --env prod --branch main
relay deploy --app my-app --env prod --branch main --replicas 3
```

Relay supports 1–16 replicas per release on the same host. The edge proxy balances requests across the replica pool. It does not provision other machines or replicate databases.

Scaling a running lane queues a deployment of its existing image when the size needs to change. Replacement replicas must become ready before traffic switches. Allow capacity for both releases during rollout. A stopped lane keeps the desired count for its next start. Existing variants keep their current containers until redeployed.

Use **Resources** in the dashboard or MCP `scale_app` for the same operation. The API is `POST /api/apps/scale` with `app`, `env`, `branch`, `replicas`, and optional `apply` (default true). Set `apply: false` to save a count without queuing a rollout. Follow the returned `deploy_id` if present; saved and running replica counts can differ after a failed resize.

## Configure readiness

Merge into `relay.config.json`, using a real health endpoint in your app:

```json
{
  "service_port": 3000,
  "replicas": 3,
  "readiness_path": "/health"
}
```

Every replacement replica must return HTTP 2xx from the configured path before its slot takes traffic. The path must be absolute, without a query or fragment. Docker and Station both support custom readiness paths. Update the Station daemon alongside relayd on WSL.

## When relayd is down

Apps, databases and edge proxies run on their own. If relayd crashes, restarts or is upgraded:

| Lane | While relayd is down |
| --- | --- |
| Public, traffic mode `edge` | Keeps serving. Open WebSockets and streams continue |
| Public, traffic mode `session` | Keeps serving each visitor from their version. Connections that were open through relayd close once and can reconnect |
| IP allowlist | Keeps serving, and the allowlist is enforced by the proxy |
| Relay login or signed link | Answers 503, because relayd must check each visitor. The lane is never opened |
| TCP | Keeps serving |

Deployments, the dashboard and repairs wait until relayd is back. It then resumes drains and brings every proxy up to date by itself.

relayd checks the Docker edge proxies every 5 seconds and restores one that was removed, stopped or does not answer. It keeps the lane's port, routes and access policy. After a failure it waits longer before each retry, up to 5 minutes, and after 10 failures it tries every 30 minutes. Repairs are listed in the audit log as `proxy.restored` and `proxy.restore_failed`. A stopped lane stays stopped.

IP allowlists use the address of the connection, or the address reported by Relay's own TLS proxy. `X-Real-Ip` and `X-Forwarded-For` from anyone else are ignored. Behind your own reverse proxy, the allowlist sees that proxy's address.

## CPU and memory

In **Resources**, Manual mode accepts CPU values such as `0.5` and memory values such as `512m`. Limits apply per container at its next start. Saving does not change existing containers.

MCP `set_app_config`, or `POST /api/apps/config`, accepts `resource_mode`, `cpu_limit`, and `mem_limit` together with the lane identity. Automatic mode ignores saved manual limits but does not dynamically autoscale or tune them. The server's host-sized default memory cap may still apply when no explicit cap is used. See [small-host settings](small-host-memory.md).

## Find logs and measurements

| Task | Dashboard | MCP / API |
| --- | --- | --- |
| Read deployment output | Build logs / deployment details | `get_deploy_logs`; `GET /api/logs/<id>` |
| Discover app, replica, variant, proxy, or service logs | Runtime logs | `get_runtime_targets`; `GET /api/runtime/logs/targets` |
| Follow running output | Runtime logs | `GET /api/runtime/logs/stream` is live SSE, not finite JSON |
| Read requests, errors, latency, visitors, and bandwidth | Analytics | `get_analytics`; `GET /api/analytics` |
| Inspect container and daemon usage | Server admin → Operations | Owner-only `get_admin_ops`; `GET /api/admin/ops` |
| Inspect edge and active-slot health | Runtime/deployment views | `get_status`; `GET /api/status` |
| Diagnose Docker, storage, DNS, TLS, or proxy setup | Server settings | `get_doctor`; `relay doctor` |

Analytics accepts `period=24h`, `7d`, or `30d`, lane fields, and an optional `variant` name or `control`. It measures proxy traffic; direct container requests are excluded. Visitor IDs rotate daily and are separate from variant-assignment cookies.

`/api/analytics` and `/api/deploys/rollout-abort` are HTTP/HTTPS-only routes. Other routes above are also exposed on the local agent socket. MCP returns a clear connection error if you use a network-only tool with `RELAY_SOCKET`.

MCP `abort_rollout` restores the previous slot only for an active monitored canary rollout with a standby slot. Use ordinary rollback for a completed release, or `cancel_deploy` for an in-progress build.
