# TCP, UDP, TURN and workers

[All documentation](README.md) · [Configuration guide](configuration.md) · [Working examples](../examples/README.md)

Use a direct service mode when an app does not speak HTTP. Relay publishes the app's socket straight from the Docker host, or runs it with no ports. The Relay dashboard and API stay on HTTPS.

| `protocol` | Use it for | Published on the host |
| --- | --- | --- |
| `tcp` | One TCP listener | `host_port` → `service_port` over TCP |
| `udp` | One UDP listener | `host_port` → `service_port` over UDP |
| `tcp+udp` | One port on both protocols | Both |
| `turn` | Coturn, with `"kind": "coturn"` | TCP and UDP listener plus a UDP relay range |
| `worker` | Queue consumers, schedulers, bots | Nothing |

Direct modes need the Docker engine on an updated Linux agent. Deploy each service as a separate project.

## Deploy a socket service

1. Make the app listen on `0.0.0.0` (all interfaces) on its service port. Relay passes the port as `PORT`.
2. Set the mode in `relay.config.json`:

   ```json
   { "protocol": "tcp+udp", "service_port": 9200 }
   ```

   `host_port` is the public port on the server. If you set only one of `service_port` and `host_port`, Relay uses it for both. Host ports must be 1024–65535.
3. Deploy from a lane with the **public** access policy:

   ```sh
   relay deploy --app sockets --env prod --branch main --engine docker
   ```

   Flags work too: `--protocol`, `--service-port` and `--host-port`.
4. Open the port in the host firewall. Clients connect to the server's IP address, or to a DNS record that points straight at it. An HTTP proxy or CDN cannot forward these sockets.

## Security

Published sockets bypass nginx, Relay Login, HTTPS termination and HTTP access rules. The app must handle its own authentication and encryption. Relay therefore refuses to publish TCP or UDP ports from a lane that is not public. Restrict access with host firewall rules. A worker publishes nothing and can run in any lane.

## TURN

Set `{ "kind": "coturn", "protocol": "turn", "service_port": 3478 }` in a dedicated app, and add these lane secrets before the first deploy:

| Key | Value |
| --- | --- |
| `TURN_SECRET` | Random hex or base64, at least 32 characters. It must match the signalling service's TURN REST secret. |
| `TURN_HOST` | Public TURN hostname, also used as the realm |
| `TURN_EXTERNAL_IP` | The single public IPv4 address that maps to the Docker host |
| `RELAY_TURN_MIN_PORT`, `RELAY_TURN_MAX_PORT` | Optional UDP relay range. Default 49160–49200, at most 512 ports, excluding the listener. |

Coturn reads these at start-up. They are kept out of build layers, process arguments and logs. Open the listener and the whole relay range, and keep port numbers unchanged across NAT. IPv6 and multiple public addresses are not configured. The [examples guide](../examples/README.md#turn) covers client URLs and verification.

### TURN over TLS

Networks that only allow HTTPS block plain TURN. To accept `turns:` connections, add two more lane secrets:

| Key | Value |
| --- | --- |
| `TURN_TLS_CERT` | Certificate chain for `TURN_HOST`, as PEM text or base64-encoded PEM |
| `TURN_TLS_KEY` | Its private key, in the same format |
| `RELAY_TURN_TLS_PORT` | Optional public port. Default 5349. `443` is allowed. |

Coturn listens on 5349 inside the container as a non-root user, and Docker maps the public port to it. Port 443 gets through the strictest networks, but only one process can hold it per IP address. If Relay's HTTPS proxy already uses 443 on this server, give TURN a second IP address or a separate host. Give clients `turns:turn.example.com:443?transport=tcp` alongside the plain URLs. Certificates are not renewed automatically: update both secrets and run `relay restart` before the certificate expires. DTLS is not enabled, because browsers do not use it for TURN.

## Readiness and rollouts

Relay treats a new container as ready when the first of these applies and passes:

1. A Docker `HEALTHCHECK` in the image reports healthy.
2. TCP: the port accepts a connection or is listening on a container interface.
3. UDP: a socket is bound on a non-loopback address.
4. Worker: the container stays up for a short time.

To read the container's sockets, Relay uses `/proc` when it runs on the same Linux host as Docker. Otherwise, for example with a remote Docker host or Docker Desktop, it runs a short-lived helper container in the app's network namespace. The helper image defaults to `busybox:1.36`; set `RELAY_PROBE_IMAGE` on the agent to use another image with `sh` and `cat`, such as one from a private mirror.

These checks show the process is listening. They do not test what it does. Add a `HEALTHCHECK` to test that.

### Default: replace in place

A host port can belong to only one container, so by default Relay stops the old container before starting the new one. Each deploy causes a short outage and drops existing connections. If the new container fails, Relay tries to restart the previous one. TURN servers always deploy this way.

### Zero-downtime deploys

For `tcp`, `udp` and `tcp+udp`, set `zero_downtime` to put a small Relay-managed nginx proxy in front of the port:

```json
{ "protocol": "tcp", "service_port": 9000, "zero_downtime": true, "drain_seconds": 120 }
```

A deploy then starts the new release beside the old one and checks it. Only then does the proxy send new connections to it. If the new release fails, nothing changes for clients.

- **TCP:** existing connections stay on the old release until they close or `drain_seconds` passes (default 60, maximum 3600). Relay removes the old container after that.
- **UDP:** datagrams go to the new release immediately. Clients keep their address and port, but the app must accept a client it has not seen before.
- **Client addresses:** the app sees the proxy's address. For TCP, set `"proxy_protocol": true` to receive the real client address in a PROXY protocol v1 header; the app must parse it. UDP apps cannot see client addresses behind the proxy.

The first deploy after you enable it moves the port from the app to the proxy, which causes one short interruption. Turning it off does the same in reverse. `relay stop` removes the proxy and `relay start` recreates it.

## Limits

- One replica. Variants, session routing, traffic splitting and `readiness_path` are unavailable.
- No HTTP hostnames on the same lane.
- Changing the mode, ports or engine of a running direct lane in the dashboard settings is refused. Stop the lane first, or deploy the change.

## Switch between HTTP and a direct mode

Deploy with `--switch-mode`:

```sh
relay deploy --protocol tcp --service-port 9000 --switch-mode   # HTTP to TCP
relay deploy --mode port --switch-mode                          # back to HTTP
```

Relay stops the lane's app containers, removes its HTTP hostnames and any draining release, and deploys in the new mode. Databases and other companions keep running. `readiness_path` is ignored for direct modes. In a terminal, `relay deploy` detects when a switch is needed and asks before uploading anything; in CI it stops with a message telling you to add the flag.

A switch never changes the lane's access policy. Publishing raw ports still requires a public lane.
