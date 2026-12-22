# Deploy an application stack

Use a stack to deploy several app directories to one Relay agent in dependency order. Each service gets a separate project named `<project>-<service>`. All services use the stack's environment, branch and connection. You can mix engines.

Put this in `relay.stack.json` beside the service directories. Use lowercase letters, digits and hyphens in project and service names.

```json
{
  "project": "shop",
  "services": {
    "web": {
      "root": "web",
      "engine": "station",
      "hostname": "shop.example.com",
      "depends_on": ["api"]
    },
    "api": {
      "root": "api",
      "engine": "docker",
      "hostname": "api.example.com",
      "replicas": 2
    },
    "jobs": {
      "root": "jobs",
      "engine": "docker",
      "protocol": "worker",
      "depends_on": ["api"]
    }
  }
}
```

For a database and cache owned by the API, add `api/relay.json`.

```json
{
  "services": [
    { "name": "db", "type": "relaydb", "profile": "auto" },
    { "name": "cache", "type": "redis" }
  ]
}
```

Run these commands in the stack directory with an updated CLI and agent.

```sh
relay stack plan
relay stack deploy --env staging --branch main
```

The plan is local. It checks service roots, dependency cycles, missing references and incompatible settings. It does not contact the server or check port availability. Pass `--file path/to/relay.stack.json` to use a different file. All roots must resolve inside its directory. Each service can have its own `relay.config.json`. Raw services also accept `host_port` and `service_port`.

The CLI waits for each rollout. A failed or offline service stops the sequence. A required companion startup error fails that lane. Completed services stay deployed. Fix the failure and rerun the command. Individual services still use normal commands such as `relay status --app shop-api --env staging --branch main`.

## Networking and data

- Dependency order does not create shared DNS, environment variables, or a cross-project network. Configure the web app's API URL and the worker's queue connection separately. Keep credentials in lane secrets.
- RelayDB belongs to the API lane and supplies its pooled database URL there. Ordinary reconciliation preserves healthy PostgreSQL when repairing a missing or failed pooler. Explicit forced restarts can still recreate both containers.
- Keep a database backup as well as Relay's metadata and credential key. The pooler repair does not back up PostgreSQL data.
- Station runs HTTP apps with replicas, TCP services, workers and private PostgreSQL, MySQL, MongoDB and Redis companions. Choose Docker for UDP, TURN, canary traffic and RelayDB. See [Station compatibility](station-engine.md#compatibility-matrix).

For a local planning example from the repository root, run `node relay-client/relay.js stack plan --file smoke-apps/relay.stack.json`.
