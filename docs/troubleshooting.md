# Troubleshooting

[All documentation](README.md) · [First deployment](getting-started.md)

Run these checks from the app folder so Relay uses the same `.relay.json` and lane as your deployment.

## The CLI cannot connect to the agent

```sh
relay doctor
```

1. Confirm `relayd` is running on the server.
2. Check the URL or socket in `.relay.json`. For remote HTTP, check that the hostname and port are reachable from your laptop.
3. For HTTP authentication failures, use `relay login --url https://relay.example.com` with your actual server URL, or check the configured static token.
4. For a Unix socket, use the agent's real socket path and check the current user's filesystem permissions. A relative path is resolved from where the CLI runs, so prefer an absolute path.

If the operating system does not expose a Unix socket, connect through HTTP. See the [CLI connection reference](../relay-client/README.md).

## A build or deployment fails

```sh
relay status
relay list
relay logs <deploy-id>
```

Replace `<deploy-id>` with the failed deployment's ID. Read the first failing build step and check:

- Docker is running and accessible to the agent on the server.
- The project builds locally with the same install/build/start commands.
- `relay.config.json` points to the correct app root, build context, and Dockerfile.
- `.relayignore` does not exclude required source files.
- The server has enough resources. For constrained machines, see [small-host memory behavior](small-host-memory.md).

Common messages:

| Message | Fix |
| --- | --- |
| `multiple applications found (...)` | Set `project_root` in `relay.config.json` to the app you want. |
| `multiple Go commands (...)` | Set `build_cmd` to build one of them with `-o /out/app`. |
| `no buildpack matched` | Set `project_root` or `kind`, or add a Dockerfile. |
| `unknown buildpack kind: ...` | Check the spelling of `kind`. Run `relay plugin list` for plugin kinds. |
| `PostgreSQL rejected the app credentials (SQLSTATE 28P01)` | A lane secret such as `DATABASE_URL` overrides the generated URL with the wrong password, or `POSTGRES_PASSWORD` changed after the volume was created. Changing it does not update an existing database. |

## A TCP or UDP service cannot be reached

1. Check the lane's access policy is **public**. Direct ports are refused on protected lanes.
2. Open the host port in the server firewall and any cloud security group. For TURN, open the whole UDP relay range too.
3. Connect to the server's IP address or a DNS-only record. An HTTP proxy or CDN cannot forward raw sockets.
4. Make sure the app listens on `0.0.0.0`, not `127.0.0.1`, on `service_port` (also set as `PORT`).

If a deploy says to use `--switch-mode`, the lane is running in the other mode or still has HTTP hostnames. Deploy again with `--switch-mode`; see [switching modes](direct-services.md#switch-between-http-and-a-direct-mode).

If readiness fails with `probe container`, the agent could not run its socket-check helper. This happens with a remote Docker host that cannot pull `busybox:1.36`. Set `RELAY_PROBE_IMAGE` on the agent to an image it can pull, or add a `HEALTHCHECK` to your Dockerfile.

## A secret value appears in an image's history

Images built by an agent from before this fix received lane secrets as a Docker build argument, and `docker history` can show it. Current agents pass secrets through a BuildKit secret mount that is never stored in the image. Redeploy each app to rebuild its image, delete old images and copies in any registry, and rotate secrets that may have been exposed.

## The deployed app asks for login

Dev and staging lanes default to Relay Login. Authenticate with the Relay identity authorized for the lane, or review the lane's access policy in the dashboard. A login screen is not evidence of a failed build.

## The deployment succeeded but its URL does not work

1. Use the URL reported by Relay or the dashboard; do not assume it is the same port as the dashboard.
2. In direct port mode, check the server's host port, network access, and the app's container service port.
3. In managed host mode, check the hostname's DNS and server routing settings.
4. Run `relay doctor` and follow any DNS, TLS, or proxy findings.
5. Confirm that you are viewing the intended app/environment/branch lane with `relay projects`.

## Data or history appears missing after a restart

Check that the agent is using the same persistent data directory. A foreground `relayd` process defaults to a `data` folder relative to its working directory; starting it elsewhere can select a different directory. Review `RELAY_DATA_DIR` or `--data-dir` and the [agent storage reference](../relayd/README.md) before moving or replacing files.

## A GitHub push does not create a deployment

- For a connected GitHub App, confirm its installation has access to the repository, that the Relay app is linked, and that the production branch is correct.
- Inspect GitHub's webhook delivery response and Relay's deployment list.
- For a manual webhook, check the repository URL mapping, selected events, and matching webhook secret.

See [GitHub delivery in the agent reference](../relayd/README.md#connected-github-delivery-workflow).

## Information to include in a bug report

Include `relay version`, the failed command, the app/environment/branch, relevant `relay doctor` findings, and the failing log excerpt. Remove tokens, passwords, connection strings, and other secret values before sharing.

## Secrets cannot be decrypted

`relay doctor` reports this when the secret key is missing or differs from the one that encrypted the stored values, often after moving `relay.db` without its key. Restore `relay-secret.key` or the original `RELAY_SECRET_KEY`, then restart relayd. If the key is lost, save each affected secret again.

If you go back to v0.1.148 or older, start it with `RELAY_SECRET_KEY` set to the content of `relay-secret.key`, because those releases do not read the file. They also refuse a database that a newer release has already migrated, so restore your copy of `relay.db` from before the update.
