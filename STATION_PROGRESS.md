# Station progress and handover

Updated 23 December 2026. Docker is still the default engine and Station is opt-in. Items 1 to 9 are in commit `42294d4`. Items 10 to 17 are in `5992bd9`. Items 18 to 25 are in `35a050a`, released as v0.1.143. Item 26 is in `d7a94b7`, released as v0.1.144.

## Dashboard (26 December 2026)

The dashboard was rebuilt in `relayd/admin` (Preact, Vite; see its README) and builds into `relayd/ui`. The previous one is kept, unused, in `relayd/archive/ui-src-next`. It was tested in Chrome against an isolated relayd with a stand-in for the Docker CLI. Not tested yet: real containers and builds, GitHub, and Station lanes.

## Setup, networking and build caches (31 December 2026, after v0.1.151-beta.1)

Found while moving a real server (Ubuntu 24.04, Docker, 8 GB) to Station:

- **Outbound traffic of running apps** (`egress_forward_linux.go`). Docker's `FORWARD DROP` policy blocked it, so a database connection timed out. The daemon now appends tagged rules per bridge, checks them every 30 s and removes them with the network. This replaces the earlier decision to only log advice. Tested in a network namespace with that policy: the previous build timed out, this one connects, survives a flushed chain, and a DROP in `DOCKER-USER` still wins.
- **Cache mounts persist** (`build_cache_mounts_linux.go`), per lane, inside the layer budget. A crash or power loss discards a cache instead of reusing half of it.
- **Build memory** (`build_memory_linux.go`): three quarters of the host instead of 2 GB, swap allowed.
- **Setup**: `relayd service enable-station` (`relayd/service_station.go`), and `relay agent install` follows the service (`relay-client/agent-service.js`).
- New transient `station.service` units use `KillMode=process`. A daemon without the `egress-forward` feature is reported in the deploy log.

One run each of a Next.js 16 app in WSL2: a code change took 91 s before and 77 s after. With changed packages, `npm ci` took 131 s with empty caches and 45 s with kept ones.

Not tested: `KillMode=process` with running lanes, and these changes on a real server.

## Station fixes (26 December 2026, v0.1.150-beta.2)

- **Session lanes answered 502 while relayd was down** (`edge_policy.go`). `28a9faf` changed the type of the route in the request context, and the fallback still looked for the old one. The unit test built the request by hand and missed it; it now uses `prepareProxyRoute`. In v0.1.148 and v0.1.149.
- **Images that do not run as root** exited at the start. Init now gives the app's user its stdout and stderr (`giveStdio`), and `copyTree` keeps owner and mode, so `/tmp` stays writable.
- **Heredocs in `RUN`** were dropped without a warning (`dockerfile.go`). `COPY` and `ADD` with a heredoc now fail the build.
- `COPY --chown` and `--chmod` are still ignored.

## Where things are

- Source: this repository. Codex stopped on 22 Dec at 10:49, with everything compiling.
- Recovery: `..\Relay-recovery-20261221-202026` (full copy, 21 Dec). `..\Relay-station-work\claude-20261222\start-source.tgz` holds every changed source file as Codex left it on 22 Dec.
- Raw data and scripts: `..\Relay-station-work\claude-20261222` (`out\` has results, `bin\` has builds). Older Codex runs are in `..\Relay-station-work\codex-202026`.
- WSL fixtures (needed by the scripts, do not delete): `~/station-dev/cdx202026/s/snapshots`, `/var/tmp/relaycomp.FM2kEG/s/oci-cache`.

## Done in this session

1. **100-container regression fixed** (`network_linux.go`, `netlink_linux.go`, `spawn_linux.go`). It was a real defect. The kernel enables a bridge port from deferred work, so under parallel launches `start` could return before the port forwarded frames. The first ARP request was dropped and only retried 1 s later. Start now waits for the port over netlink.
2. **Route switching** (`bluegreen.go`, `route_journal_linux.go`, `daemon_linux.go`):
   - The proxy decodes the new route while the daemon flushes it, then a commit line activates it.
   - If activation cannot be confirmed, the previous route is restored on disk and in the proxy. Before, the failed route stayed on disk and the next daemon start would have activated it.
   - A failed disk flush no longer leaves a readable record.
   - A flush slower than the control-socket deadline no longer reports a false failure.
   - Journals are preallocated, and old ones are removed.
3. **Proxy supervision** (`proxy_supervise_linux.go`). The daemon restarts a proxy that dies, and brings proxies back after a host restart, on the stored route.
4. **Stop during restart** (`daemon_runtime_linux.go`). A stop could race with an automatic restart and leave a cgroup and interface behind. A restarting container also keeps its address reserved.
5. **relayd** replaces proxies started by an older Station release instead of failing the deploy (`runtime_station.go`, `station_agent_client.go`, `station_agent_types.go`).
6. New tests: `station/route_journal_linux_test.go`.
7. **Interrupted launches** (`daemon_linux.go`, `daemon_runtime_linux.go`). The daemon records a launch before creating anything. After a crash, the next daemon removes everything belonging to launches that were never answered.
8. **Docker firewall warning** (`network_egress_linux.go`). If a host chain drops forwarded packets by default, as Docker's does on native Linux, the daemon logs the commands that admit the bridge. It never changes host rules.
9. Docs corrected: `docs/station-engine.md`, `docs/station-performance.md`, `docs/stacks.md`.

10. **Engine switching** (`relayd/main.go`, `runtime_engine.go`, `promotion.go`):
   - A recreated Docker edge proxy is now probed on `/__relay/health`. Probing `/` in session mode went through relayd and waited on the lane lock the deploy itself held, so it always timed out after 15 s.
   - Start, restart and rollback refuse an image built for the other engine. Before, Station tried to pull the Docker tag from a registry (HTTP 401).
   - Settings refuse to switch a live lane to an engine its image was not built for. Path: stop, switch, deploy, start.
   - Tests: `relayd/engine_switch_test.go`. Also covered by the end-to-end run below.
11. **Lane audit** (both engines). Tests: `relayd/lane_lifecycle_regression_test.go`, `station/network_restore_linux_test.go`.
   - `claimLane`: start, stop, restart, expiry and deploys can no longer overlap on a lane (409). Never hold `edgeProxyLock` across a readiness wait or drain cleanup.
   - Stop ends a drain, and stops leftovers of the other engine. A slot that is not running is never recorded as standby. Start and restart restore the public route.
   - A failed Docker proxy replacement restores the previous proxy. A busy host port is detected before the old proxy is removed (both engines).
   - `RELAY_ROLLOUT_DRAIN_SECONDS=0` no longer deadlocks a rollout.
   - Rollback, promotion and canary rollback clear the build hash. Docker rollback and scale get companion URLs. `.relay.json` volumes apply to the first Docker rollout.
   - Pruning keeps images that any lane runs or rolls back to. Housekeeping no longer runs `docker image prune -a`.
   - Station: named networks are rebuilt after the run directory is lost, and ports are republished after a restart.
12. **Dashboard light mode**: dark-only colors now follow theme variables, the saved mode applies before first paint, and Appearance no longer stacks old options on each save.
13. **Persistent storage** (`station/storage*.go`). Volumes, databases, images and metadata moved from `/tmp/relay-native` to `/var/lib/relay/station`. Defaults, migration and recovery are described in `docs/station-engine.md`. Bridge names and MAC addresses change after a migration, because they derive from the directory. Container network records are updated to match.
14. **Per-lane runtime state** (`relayd/lane_runtime_state.go`, migrations 14 and 15):
   - The readiness path is stored with each image, and used by start, restart, rollback and scale.
   - Each slot keeps the port it runs on, so changing `service_port` no longer misroutes a draining version. A rollback uses the port its image last answered on.
   - Drains resume after a relayd restart, on both engines.
   - Deleting a lane or project fails, with nothing deleted, if a Station container cannot be stopped. It lists the volumes it kept.
   - Stopping a Station lane also stops that lane's own databases, after the app. Volumes, credentials and other lanes are not touched.
   - A Station database that was already initialized is not started on a missing or empty volume.
15. **Found by the end-to-end runs, and fixed:**
   - Docker databases were removed with `docker rm -f`, a SIGKILL. Redis lost every write since its last save. They now get 30 s to stop.
   - Deleting a scaled Docker lane left its extra replicas running.
   - Docker refused images with a file at `/app`, because of the Vite cache mount.
   - Long lane names made the proxy control socket path exceed the kernel limit, so Station deploys failed.
   - Parallel Station builds failed when they pulled the same base image for the first time.
16. A Station volume in use can no longer be deleted when it is referenced by name.
17. The dashboard shows a warning while Station still stores data in the old directory.

18. **Lanes no longer depend on relayd** (`relayd/edge_policy.go`, `station/edge_policy.go`). The edge proxies decide public and IP-allowlist lanes themselves. Login and signed-link lanes answer 503 while relayd is down. Session lanes go straight to each visitor's version. `docs/scaling-and-operations.md` has the table.
19. **Docker proxies repair themselves** (`relayd/edge_heal.go`): removed, stopped or frozen proxies, direct TCP proxies and the TLS proxy. The last working configuration is used only if it enforces the same access rules.
20. **Access fixes**: forged `X-Real-Ip` or `X-Forwarded-For` headers no longer pass an IP allowlist, signed links work through the proxy, an unreadable policy refuses access, and a policy change waits until the running proxy enforces it.
21. relayd stops gracefully: it closes its listener at once and lets the requests it carries finish.
22. Two lanes deployed for the first time at the same moment no longer choose the same host port.
23. Session lanes on Station answered "invalid lane" through relayd. Fixed.
24. The dashboard asks before an engine switch and says that no data moves. The only remaining design findings in the source are the optional Inter and Geist fonts in Appearance. They are intentional and unchanged, like the violet status label and the tab underline.
25. `tests/native`: validation and soak test, and a workflow that runs both on a disposable native Linux VM.

26. relayd never looks up images it built itself on Docker Hub. A lane whose image is gone asks for a new deploy.

Relay has no per-lane request rate limits in its edge proxies, so there were none to preserve. The webhook and login limits are in relayd.

More new tests: `station/lifecycle_leak_linux_test.go`, `relayd/station_release_linux_test.go`, and a drop-policy case in `station/network_egress_linux_test.go`.

## Releases

| Version | Source commit | GitHub | npm |
|---|---|---|---|
| 0.1.143 | `35a050a` | [release](https://github.com/Relay-CI/Relay/releases/tag/v0.1.143) | [relay](https://www.npmjs.com/package/@relay-org/relay/v/0.1.143), [relay-mcp](https://www.npmjs.com/package/@relay-org/relay-mcp/v/0.1.143) |
| 0.1.144 | `d7a94b7` | [release](https://github.com/Relay-CI/Relay/releases/tag/v0.1.144) | [relay](https://www.npmjs.com/package/@relay-org/relay/v/0.1.144), [relay-mcp](https://www.npmjs.com/package/@relay-org/relay-mcp/v/0.1.144) |

CI and the release workflow passed for both.

## Native Linux run on a GitHub runner, 22 December: not usable

[This run](https://github.com/Relay-CI/Relay/actions/runs/51031122848) of commit `35a050a` finished with an error. At least one of its three test steps failed, and it is not known which one. The workflow did not publish the results: `sudo` dropped a variable, and the upload could not read files owned by root. A corrected workflow is ready but not pushed. **So there is still no valid native Linux result.**

## tests/native in a local container, 22 December

relayd, Docker 29 and Station in one privileged container on Docker Desktop's Linux VM, limited to 8 CPUs and 5 GB. Every check passed. The Station cancellation check first failed because of an error in the test and passed when repeated.

| | Docker | Station |
|---|---:|---:|
| 45 s of traffic with a deploy and a rollback | 80,804 requests, 0 failed | 106,044 requests, 0 failed |
| relayd killed for 8 s, public edge lane | 18,624 requests, 0 failed | 20,599 requests, 0 failed |
| relayd killed for 8 s, session lane | 7,806 requests, 0 failed | 17,135 requests, 0 failed |
| Open WebSockets and streams broken by that (edge lane) | 0 of 8 | 0 of 8 |
| Crashed proxy serves again | 2.8 s | 0.1 s |
| Removed proxy serves again | 4 to 6 s | not applicable |
| Frozen proxy serves again | 17 s | not tested |
| Edge throughput, 16 clients | 5,886 requests/s | 2,786 requests/s |
| Edge latency, median / P95 / P99 | 1.9 / 4.7 / 27.5 ms | 4.3 / 15.1 / 33.4 ms |
| Edge CPU / engine memory | 4.5 cores / 254 MB | 5.7 cores / 32 MB |
| Start to HTTP ready, median / P95 / P99 (30 runs) | 247 / 257 / 264 ms | 13.7 / 24.3 / 24.6 ms |
| 100 containers ready / removed (one run) | 8,842 / 9,692 ms | 698 / 111 ms |

Station starts much faster, but its proxy carries about half the traffic of nginx on the Docker side and uses more CPU. (Superseded: the proxy kept only two idle connections per app. See "Application benchmark" below.)

A 12-minute soak, including one hard kill and resume, ran 14 cycles and 115,951 requests with none failed, and no growth in processes, network devices, mounts or open files. That does not replace the 72-hour test. A launch of 50 containers was not measured.

## Results, 22 December, final build (`bin\final`)

| | Docker | Station before | Station now |
|---|---:|---:|---:|
| Start to HTTP ready, median | 243 ms | 12.0 ms | 12.4 ms (12.9 in the Docker comparison) |
| 100 containers ready, median | 7,221 ms | 1,357 ms | 410 ms |
| 100 containers removed, median | 11,050 ms | about 121 ms | about 115 ms |
| Route switch, median / p99 | none | 2.61 / 5.67 ms | 2.42 to 2.45 / 3.2 to 4.4 ms |

"Station before" is the tree as Codex left it, rebuilt and measured the same day. Single-container start has not changed: the differences are noise. The inherited build measures 1.03 ms per switch today because it does not flush to disk. One durable 4 KiB write alone takes 1.19 ms here.

Start-up breakdown (12 ms): app 4.7, Go runtime of the init process about 1.7, veth and bridge 1.4, clone 0.9, records and overlay 0.8, cgroup 0.4, the rest mounts and security setup.

## Tests, final build

All passing, none skipped in WSL:
- 45 Station tests (integration, network, journal, proxy, leaks).
- relayd on Linux: releases under live traffic, rollout with replicas, TCP and worker, and PostgreSQL, MySQL, MongoDB and Redis companions.
- `chaos.py`: 40 daemon kills during route switches. Stored and served routes always matched and no request failed.
- `chaos2.py`: 25 daemon kills during parallel launches. No acknowledged container lost, nothing leaked.
- relayd, Station and relay-client (24) suites on Windows. The UI type check is clean.

Commands, from Git Bash in `..\Relay-station-work\claude-20261222` with `MSYS_NO_PATHCONV=1` and `H=<WSL path of that directory>`:

```bash
bash build.sh NAME          # builds bin/NAME, bin/NAME.test and bin/driver from the tree
IT=1 NFT=1 WSLENV=IT:NFT wsl.exe -d Ubuntu -u root -e bash $H/unit.sh NAME.test 'REGEX'
wsl.exe -d Ubuntu -u root -e bash $H/suite.sh NAME LABEL fresh.body   # or swap, density (REPS=), chaos, chaos2, finalbench
# relayd: GOOS=linux CGO_ENABLED=0 go test -c -o <work dir>/bin/relayd.test .   (in relayd/)
wsl.exe -d Ubuntu -u root -e bash $H/relayd-lx.sh NAME 'TestStationLinux' LABEL
```

Each run uses its own network namespace, state, cgroup and temporary directory, and removes them. Tests can run in parallel. Run benchmarks alone. Use `-e` with `wsl.exe`: with `--`, a shell expands `$variables` too early.

## End-to-end results, 22 December

Real relayd, Docker 29.10.2 and Station daemon, on disposable lanes. relayd and Station ran in a privileged container on Docker Desktop's Linux VM. The scripts are in `e2e\` in the work directory.

| | Docker, Linux relayd | Station, Linux relayd | Docker, `relayd.exe` on Windows |
|---|---|---|---|
| Deploy with a custom readiness path | pass | pass | pass |
| Port change 3000 to 8080 under load, with a 5 s request in flight | 0 of 455 requests failed | 0 of 420 failed | 0 of 354 failed |
| Release that never becomes ready | old version kept | old version kept | old version kept |
| Scale to 3 and back, rollback, stop, start, restart | pass | pass | pass |
| Three lifecycle requests at once | one runs, two get 409 | same | same |
| Redis data after each step | kept | kept | kept |
| relayd killed during a drain | drain resumes | drain resumes | drain resumes |
| Edge proxy process killed | recovers by itself | recovers by itself | recovers by itself |
| Edge proxy container removed by hand (now repaired, see item 19) | needs a lane restart | not applicable | needs a lane restart |
| Station daemon killed | not applicable | traffic unaffected | not applicable |
| Every relayd and Station process killed, then started | Docker lane kept running | lane and data back | not run |
| Lane deletion | nothing left in Docker | volume kept and named | nothing left in Docker |

Docker to Station to Docker to Station passes. Each engine keeps its own database, and nothing is copied between them. 16 parallel Docker to Station switches passed as well.

Storage migration (`mig.sh`), with PostgreSQL, MySQL, MongoDB and Redis written by the previous release in `/tmp/relay-native`: refused while the databases run, killed four times and resumed, 1480 files identical in both places, same content after the migration and after a simulated reboot.

Also passing on this code: the relayd suite on Windows, the Station suite in WSL (49 tests) and on Windows, relayd against a real Station daemon in WSL, UI type check, lint, build, and the light and dark scan of the dashboard.

## Application benchmark and speed work, 23 December (not released)

The code is in `89cd48b`. That commit skipped CI, so the commit after it, which changes only this file, runs CI on the same code. Do not skip CI again. A push to `main` that changes only `.md` files runs CI and does not release. Other pushes publish a beta; see `docs/release-versioning.md`.

`tests/appbench` runs a real application (Across) on both engines. The baseline, five repetitions on `39dd3d3` in Docker Desktop's Linux VM, is in `tests/appbench/results/2026-12-23-across-wsl2`. It led to these changes:

- **Connection reuse** (`station/proxy_transport.go`, `relayd/edge_fastpath.go`): 256 idle connections per app instead of 2, closed after 4 s.
- **Session route** (`relayd/edge_fastpath.go`, `edge_presence.go`): lane state, slot ports and presence come from memory. Every writer of `app_state` or `lane_topology` must call `edgeRoutesChanged`; a one-second expiry bounds a missed one. Presence is written in batches every 200 ms, so a crash can lose the last batch. Expired rows are deleted after a day. `docker inspect` no longer runs under the lane lock while a lane has traffic.
- **Build layers** (`station/build_layers_linux.go`): one overlay layer per RUN replaces the copied stage cache, which was never pruned. Limit: `STATION_BUILD_CACHE_MB`, by default a tenth of the disk up to 10 GB. The first build after an upgrade is uncached, and old `stage-cache` entries are removed after it.
- **Build CPU**: the limit of 2 CPUs is gone. Builds have a low CPU weight instead, which counts only against other Station containers.
- **Fixes**: CORS preflights reach the app in session mode, and status and doctor ask the engine that runs the lane.

Medians of five repetitions, before (`2026-12-23-across-wsl2`) and after (`2026-12-23-across-wsl2-after`). The machine was about 8% slower in the second run, measured directly on the app, and the numbers are not corrected for it.

| | Docker before | Docker after | Station before | Station after |
|---|---:|---:|---:|---:|
| Small page, edge proxy, 100 connections, requests/s | 5,655 | 5,193 | 1,578 | 11,449 |
| Small page, full route, edge mode, 100 connections | 3,519 | 3,024 | 1,228 | 5,559 |
| Small page, full route, session mode, 25 connections | 1,064 | 1,963 | 1,660 | 3,226 |
| Account request (database), session mode, 25 connections | 472 | 492 | 579 | 592 |
| Deploy after a code change, s | 39.1 | 37.0 | 66.3 | 26.9 |
| Redeploy without a code change, s | 7.3 | 6.4 | 1.9 | 1.1 |

Not better: WebSocket round trips in edge mode are 5 to 8% slower on Station than on Docker, requests that wait for the database gain little, and 35 MB downloads in session mode on Docker vary between 6 and 17 per second in both runs.

Checks: the relayd and Station suites pass in CI on Linux, `TestIntegrationBuildLayers` and the other root tests passed in the sandbox (56), the load generator is within 2 to 11% of `wrk`, and the benchmark's memory guard aborts and cleans up.

Open: status and doctor on a live Station lane, and any run on native Linux. A running Station proxy keeps its old code until it is replaced.

### Go rebuilds on Docker Desktop

Station now saves the Go compiler cache separately when an intermediate Linux stage ends with a simple root `RUN go build` using the default cache path. The first successful compile populates it. Later builds get private overlay mounts, so their writes disappear when the step finishes. The project path, build instructions, network setting and parent layer determine which cache is available. It counts against `STATION_BUILD_CACHE_MB`. A zero budget disables reuse. Explicit cache mounts and existing cache directories keep their previous behavior.

The final stage also skips hashing files copied after the last `RUN`. It still copies the current files on every build.

On this PC, one paired Across rebuild with `--phases rebuild --reps 1` took 2.96 s on Station and 40.57 s on Docker. Each served 6,000 health probes without a failure. A separate Station-only run changed a startup message on every deploy and verified each marker in the running binary. The five deploys took 1.95, 3.29, 2.35, 2.35 and 4.80 s, measured from the deploy request to readiness without the continuous probes. The median was 2.35 s. These are warm rebuilds. A cold build still downloads dependencies and compiles them.

Five asset-only deploys took 1.13 s at the median. Each reused the compiled layer and the new file was verified in the running container.

## Not done and known limits

- While relayd is down, lanes with Relay login or signed links answer 503. Session lanes keep serving, but WebSockets and streams that were open through relayd close once if it crashes.
- relayd repairs proxies, so one that is removed while relayd is down comes back only with relayd. A crashed proxy is restarted by Docker or the Station daemon.
- Station cannot log in to a registry, so private base images need Docker.
- A lane can answer 409 for a moment after its deploy reports success, until the deploy releases the lane.
- Switching engines does not copy databases. The deploy log says so.
- The old Station directory is kept after a migration. `station storage cleanup --yes` deletes it.
- Not available on Station, refused by relayd with an error: UDP, TURN, canary traffic, RelayDB, PROXY protocol, IP allowlist on TCP.
- Not tested: Station on Windows end to end with these binaries, a real host reboot (only simulated), registry pulls of private images on Docker, an upgrade on a real server.
- Container records are not flushed to disk unless `STATION_FSYNC=1`. A power cut within seconds of a start can lose the record.
- A route whose two journal slots are both damaged keeps serving but cannot switch. The next `/proxy/start` replaces it.

## Release blockers

Station stays experimental and Docker stays the default until these are resolved:

1. No valid run on native Linux, on bare metal or a cloud VM. The run on a GitHub runner failed, see above.
2. No 72-hour soak test.
3. User namespaces are off by default, and no decision on that is documented.
4. No tool to move data from Docker to Station, and the unavailable features above.

## Native Linux benchmark

Use a disposable machine with cgroup v2, not a production server. It needs root, the Go version in `station/go.mod` or newer, `python3`, `iproute2`, `util-linux` and, for the comparison, a local Docker daemon. The script uses its own state, run directory and cgroup, and does not touch an installed Station.

```bash
git clone https://github.com/Relay-CI/Relay.git && cd Relay
stat -fc %T /sys/fs/cgroup        # must print cgroup2fs
go version && docker info --format '{{.ServerVersion}} {{.CgroupVersion}}'

# Everything, Station next to Docker
sudo env PATH="$PATH" ENGINES=station,docker MODE=all ITERATIONS=100 DENSITY=100 \
  bash station/bench/run-native-linux.sh "$PWD/native-results"
```

The output directory must not exist yet, and only root can read it. To continue an interrupted run, repeat the command with `RESUME=1` and the same settings and directory. `WORKLOAD=python` or `node` measures those runtimes. Keep the whole result directory: it holds the raw samples and the report.

## 72-hour soak test

Follow [`tests/native/README.md`](tests/native/README.md#72-hour-soak-test). It runs without this or any other session, saves every step, and continues after an interruption. It needs approval before it runs on a production server.

## Next steps

1. Run the commands above on a cloud VM with Docker, and check the firewall advice there.
2. Test Station on Windows end to end.
3. Run the 72-hour soak test, then `chaos.py` and `chaos2.py`.
4. Add relayd tests for replacing a proxy started by an older release.
