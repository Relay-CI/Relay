Docker stays the default engine. Station stays experimental: it has not finished its 72-hour soak test, does not use user namespaces by default, and has no tool to move data from Docker.

## Added

- **Lanes keep serving while relayd is down.** The edge proxies of both engines no longer ask relayd about requests to public lanes, so a crash, restart or upgrade of relayd does not interrupt them, including open WebSockets and streams. IP allowlists are enforced in the proxy itself. Lanes with Relay login or signed links answer 503 until relayd can check access again. They are never opened.
- **Docker edge proxies repair themselves.** relayd restores proxies that were removed, stopped or stopped answering, with their routes and access policy. It retries with a growing delay and records each repair in the audit log.
- `tests/native`: a validation and soak test for real Linux machines, with an isolated mode for servers that already run Relay.
- The dashboard asks for confirmation before switching a lane's engine, and says that Docker and Station keep separate databases and volumes and that nothing is copied.
- Station keeps volumes, databases and images in a persistent directory instead of `/tmp`, with a verified, resumable migration (`station storage status`, `migrate`, `cleanup`).

## Fixed

- Switching a lane between Docker and Station, including readiness timeouts and pulls of images that only exist in the other engine.
- Rollback, start and scale use the port and readiness path of the image they run.
- Drains continue after a relayd restart.
- Two lanes deployed for the first time at the same moment no longer choose the same host port.
- Session lanes on Station answered "invalid lane".
- Docker databases get 30 seconds to shut down. Redis could lose recent writes before.
- Deleting a scaled lane removes all its replicas. Pruning keeps images that lanes run or can roll back to.
- Docker builds of images that contain a file named `/app`, long lane names on Station, and parallel first pulls on Station.
- The dashboard is readable in light mode.
- A second Relay on the same Docker host no longer removes the first one's TLS proxy.

## Security

- An IP allowlist could be passed with a forged `X-Real-Ip` header on Docker, or `X-Forwarded-For` on Station. The address now comes from the connection, or from Relay's own TLS proxy.
- Signed links now work through the edge proxy. Before, they were always refused.
- If relayd cannot read a lane's access policy, access is refused. Before, a default policy was used.
- Changing a lane's access policy applies to the running proxy at once.

## Before you upgrade

- On the first deploy or relayd start after the upgrade, each lane's edge proxy gets a new configuration. On Station, the proxy process is replaced once, which closes its open connections.
- If you run your own reverse proxy in front of a lane's port, an IP allowlist now sees the address of that proxy, because `X-Real-Ip` is no longer trusted. Filter in your proxy, or let Relay serve the domain.
