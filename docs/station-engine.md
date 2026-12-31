# Station engine: architecture, security, performance and readiness

Status on December 22, 2026: **Station is not ready to replace Docker as Relay's default engine.** The core runtime is much faster than Docker on the workloads measured here and passes its isolation tests. But some Relay features are not available on Station, nothing has been measured on native Linux hardware yet, and the release gates at the end of this page are not met. Docker stays the default. Station is used only when a project or command selects it (`--engine station`, `RELAY_DEFAULT_ENGINE=station`).

Every number on this page was measured locally on one machine unless marked otherwise. Raw samples, CSV files, charts and a generated summary are in [`station/bench/results/2026-12-21-wsl2/`](../station/bench/results/2026-12-21-wsl2/summary.md).

## Linux setup for Relay

On a Linux systemd host, install the matching `relayd` and `station` binaries together and run relayd as root: `sudo relayd service enable-station` changes an installed service. Stop the lane, save Station in the dashboard, deploy, then start the lane. The first deployment may take longer while Station moves and verifies existing storage. The deploy log reports progress while Relay waits for daemon health.

Relay reuses a healthy daemon or starts an existing `station.service`. If no unit exists, it launches a transient systemd service using the installed binary and a local Unix socket. On reboot, relayd requests the service again for active Station lanes. Docker-only installations do not start Station. A custom `STATION_SOCKET` requires an externally managed daemon. `RELAY_STATION_DAEMON=0` disables daemon access.

Relay launches Linux Dockerfile builds with an isolated bridge per `RUN`. These builds can make outbound connections. Set `STATION_BUILD_NETWORK=none` on relayd for offline builds. Standalone Station builds remain offline by default. Bridge DNS uses reachable IPv4 nameservers from the host configuration, then systemd-resolved's upstream configuration, then the public fallback.

On Docker hosts with the iptables `FORWARD` policy set to `DROP` and a `DOCKER-USER` jump, Relay-managed builds append temporary rules for the build address, bridge and default uplink. They allow UDP 53, TCP 53/80/443 and established or related replies. Earlier firewall decisions still apply. Station removes the rules when the step finishes or is cancelled. Set `STATION_BUILD_FORWARD=off` on relayd to manage forwarding for builds yourself.

For running apps on such hosts, the Station daemon appends rules for each of its bridges, tagged `station-egress-<bridge>`. Apps can open outgoing connections and receive the replies. New connections from outside, other Station networks and Docker containers stay blocked. Rules in `DOCKER-USER` still decide first. The daemon restores the rules within 30 seconds after a firewall reload and removes them with the network. Set `STATION_FORWARD=off` on relayd to manage this yourself.

Directories of `RUN --mount=type=cache` are kept between builds of the same lane, like in Docker, and never shared between lanes. They count against `STATION_BUILD_CACHE_MB` with the build layers, and the least recently used are removed first. If a second build of the lane runs at the same time, it starts with empty ones.

Each build step may use three quarters of the host's memory (at least 2 GB), plus swap. Set `RELAY_BUILD_MEMORY_LIMIT` on relayd, for example `5g`, to change this, or `0` to remove the limit. Large Next.js builds need the most.

The host must support bridge egress and IPv4 forwarding. Apart from the tagged rules above, Relay leaves the host forwarding policy, global sysctls, DNS files and operator-created firewall rules unchanged. Use `relay cancel <deploy-id>` or **Cancel build** to stop a build. Closing the log stream leaves it running.

## How a Station deploy runs

```
relayd ──(Unix socket 0600, or TCP + bearer token from Windows)──► station daemon (root, one process)
                                                                      │
   POST /container/run ──► record ─► overlay dirs (tmpfs) ─► cgroup (CLONE_INTO_CGROUP)
                           clone(NEWPID|NEWNS|NEWUTS|NEWIPC|NEWNET|NEWCGROUP) re-exec of station as init
                           host side: one rtnetlink veth create, peer placed directly in the netns
                           init: net config ─ overlay mount ─ open_tree/move_mount binds ─ pivot_root
                                 ─ proc/sys/dev/masks ─ user ─ capabilities ─ no_new_privs ─ seccomp ─ execve
                           status pipe: EOF = exec succeeded, data = error reported synchronously
   POST /container/wait-ready ──► the daemon probes the container from the host namespace (0.25 ms → 20 ms backoff)
   POST /proxy/swap ──► route staged in the proxy, flushed to the journal, committed; reply once it is live
   POST /container/stop ──► SIGTERM via pidfd ─ grace ─ cgroup.kill ─ veth/address release ─ rootfs removal
```

- **Supervision.** The daemon holds a pidfd per container and waits on it directly, with no polling and no shim process per container. Restart policies (`always`, `unless-stopped`, `on-failure`) use exponential backoff from 100 ms up to 30 s, reset after 10 s of healthy uptime. When the daemon restarts, it re-adopts running containers without restarting them, restarts dead ones that have a restart policy, and kills orphaned cgroups.
- **Networking.** Each Relay network gets its own bridge (`stn` + 8 hex characters, hashed from the state directory and the network name) and its own /24 subnet from 10.89.0.0/16 onwards. Subnets already in use on the host are skipped. The default network is `station0` on 10.88.0.0/16. Without iptables, forwarding is disabled on the bridges, so networks cannot reach each other. With iptables, egress is NATed and the `STATION-ISOLATION` chain separates the networks. `station network prune` removes bridges that no container uses.
- **Publishing on Windows.** WSL2 makes a newly bound port reachable from Windows only once its localhost relay notices the listener. That took 160–990 ms in these measurements. The daemon keeps a pool of loopback listeners (`STATION_PUBLISH_POOL`, default 8 when TCP is enabled) that WSL has already forwarded. A published bridge container is given one of them, and the daemon relays each TCP connection with splice(2). Before this change, relayd ran Windows containers in the host network namespace. They now get their own namespace.
- **Storage.** Snapshots are read-only overlay lower directories. The upper and work directories, the merged mount point and the generated `/etc` files live under `STATION_RUN_DIR` (default `/run/station`, a tmpfs) and are deleted when the container stops. On WSL2's ext4, a `mkdir` costs 362 µs versus 4.5 µs on tmpfs. The overlay is mounted inside the container's own mount namespace, so there is no host mount to leak.
- **Traffic switching.** There is one proxy process per app. Its routes live in a journal with two slots. Each switch overwrites only the older slot, so an interrupted write leaves the previous route intact, and a checksum rejects torn records. The daemon sends the new route to the proxy, flushes it to disk while the proxy decodes it, then commits. The proxy publishes it with a single atomic pointer store and confirms the exact generation. Requests already in flight finish on the old upstream.
- **Failed switches.** If the proxy does not confirm, the daemon stores and activates the previous route again and returns an error, so relayd can discard the candidate. If the disk flush fails, the route does not change.
- **Proxy recovery.** The daemon restarts a proxy that dies, and starts proxies again after a host restart, on the stored route. Proxies started by an older Station release cannot confirm switches. relayd replaces them on the next deploy, which interrupts new connections briefly.
- **Access rules.** The proxy decides public and IP-allowlist lanes itself, so they serve while relayd is down. For Relay login and signed links it asks relayd about every request and answers 503 when it gets no clear answer. See [When relayd is down](scaling-and-operations.md#when-relayd-is-down).
- **Interrupted launches.** The daemon records each launch before creating anything. If it is killed before answering, the next daemon removes the container, cgroup, address and files of that launch.

## Where data is stored

Station keeps persistent data (volumes, databases, images, snapshots, routes and container records) apart from temporary runtime files.

| | Persistent data (`STATION_STATE_DIR`) | Runtime files (`STATION_RUN_DIR`) |
|---|---|---|
| Linux, as root | `/var/lib/relay/station` | `/run/station` |
| Linux, as a user | `$XDG_STATE_HOME/relay/station`, or `~/.local/state/relay/station` | |
| Windows | `%LOCALAPPDATA%\Relay\Station`; the WSL daemon uses the Linux path | |
| macOS | `~/Library/Application Support/Relay/Station` | |

Releases before this one stored everything in `$TMPDIR/relay-native`, usually under `/tmp`, which some systems clear on reboot. At start, the daemon moves that data to the new location if nothing is running from it. If containers are running, it keeps using the old directory and reports a warning in its log, in `/health` and in the dashboard. Station never starts with empty storage while old data exists.

```bash
station storage status            # paths, layout and pending migration
station storage migrate --stop    # stop Station's workloads and daemon, then migrate
station storage cleanup --yes     # delete the original, once you are satisfied
```

The migration copies every file with a checksum, reads the copy back to verify it, and only then activates the new directory. The original is not changed. If it is interrupted, run it again and it resumes. Start the daemon, or relayd on Windows, afterwards.

## Security model

Measured inside a container: the security probe and the `TestIntegration*` suite in `station/integration_linux_test.go`, 17 tests, all passing as root on WSL2.

| Control | Default | Verified by |
|---|---|---|
| Namespaces | pid, mount, uts, ipc, net (bridge/none), cgroup | probe: cgroup view `0::/`, own eth0 |
| Capabilities | Docker's default set minus `NET_RAW` and `MKNOD` (CapEff `a00405fb`); bounding set reduced to match; ambient cleared. `SYS_ADMIN`, `NET_ADMIN`, `BPF`, `SYS_PTRACE`, `SYS_MODULE` and similar are refused even when requested | probe, `DefaultIsolation`, `NonRootUser` (CapEff 0) |
| no_new_privs | on (`allow_privilege_escalation` opts out) | probe |
| seccomp | arch check (kill), x32 blocked, clone with namespace flags → EPERM, clone3 → ENOSYS, denylist: mount family, new mount API, setns/unshare, bpf, perf, keyrings, kexec/modules, ptrace-like process_vm_*, reboot, clock/time setting, swap, userfaultfd | probe: `mount`, `unshare -U` and `reboot` fail |
| Filesystem | `/proc` masks and read-only paths match Docker's list; `/sys` and cgroupfs read-only; `/dev` is a tmpfs holding only null, zero, full, random, urandom, tty, pts, shm and mqueue; overlay mounted `nodev`; volumes `nosuid,nodev`; optional read-only root with tmpfs mounts | probe, `ReadOnlyRootfsAndTmpfs` |
| Image symlinks | binds are resolved inside the new root; an image whose `/etc` points at a host path cannot make Station write to the host | `SymlinkImageCannotTouchHost` |
| Resources (cgroup v2) | pids.max 4096 by default, memory.max plus swap.max (Docker semantics), memory.oom.group, cpu.max, cpu/io weight | `MemoryLimitOOM`, `PidsLimit`, `CPULimit` (0.25 CPU set, 0.250 measured) |
| `station exec` | `nsenter` started inside the container's cgroup, joins its cgroup namespace, then a Station finisher applies the container's user, capabilities, no_new_privs and seccomp before exec | `ExecIsConfined` |
| Daemon API | Unix socket 0600 (optional group: `STATION_SOCKET_GROUP`); TCP for the Windows host needs a random bearer token from a root-only (0600) file, compared in constant time; requests carrying browser `Origin`/`Sec-Fetch` headers are rejected | manual |
| Environment | container env starts empty; Relay-protected keys are set last and cannot be overridden | unit test |

Not yet done:
- user namespaces are not on by default (rootless mode exists but is untested at scale);
- no AppArmor or SELinux profile;
- no image signature verification;
- the per-app proxy listens on all addresses unless `STATION_PROXY_BIND` is set;
- no outbound internet unless the host has IPv4 forwarding enabled. Station then adds its own nftables table (or tagged iptables rules) and never changes other host rules;
- on native Linux hosts running Docker, Docker's default drop policy also applies to Station's bridges. The daemon logs the commands that admit a bridge. This was tested with a simulated policy, not with a native Docker host.

## Measurements, December 22, 2026

Same machine, app, limits and readiness check as the December 21 runs below. Docker Engine 29.10.2 and Station ran in alternating blocks on the same WSL2 kernel, with no failures. Raw samples are JSON and CSV files outside the repository; `STATION_PROGRESS.md` says where.

| Median, ms | Docker | Station | Improvement |
|---|---:|---:|---:|
| Start → HTTP ready (100 / 200 runs) | 243 | 12.9 | 19× |
| Stop and remove one container | 212 | 2.7 | 79× |
| 100 containers serving HTTP, 16 at a time (2 runs each) | 7,221 | 411 | 18× |
| 100 containers stopped and removed | 11,050 | 126 | 88× |

Station against the build of the previous day, on the same day:

| | Before | After |
|---|---:|---:|
| 100 containers serving HTTP, median of 6 and 15 runs | 1,357 ms | 410 ms |
| Containers delayed by a full second | 29 of 600 | 0 of 1,500 |
| Durable route switch, median (p99) | 2.61 (5.67) ms | 2.42 (3.30) ms |

- **The one-second delays** came from the kernel enabling a bridge port slightly after the container had started. The first ARP request was dropped and retried a second later. Start now waits for the port.
- **Route switches cannot reach the 1.28 ms measured on December 21 and stay durable.** That build did not flush the route to disk. One 4 KiB durable write takes 1.19 ms on this disk by itself.
- **A 500× faster start is not possible for this app.** 500× faster than Docker's 243 ms is 0.49 ms, and the app alone needs about 4.7 ms to answer.

## Measurements, December 21, 2026

Hardware and software:
- AMD Ryzen 9 5900HX (16 threads), 7.6 GiB visible to WSL2;
- Windows 11 with WSL2 kernel 6.18.58.1-microsoft-standard-WSL2 and Ubuntu 26.04.1;
- Docker Desktop with Engine 29.10.2 (runc, overlayfs, cgroup v2) on the same kernel. Docker Desktop's engine runs in the same WSL2 VM.

Method:
- Go 1.27.4, git commit 7dad079 plus the uncommitted changes in this working tree.
- Both engines ran the same statically linked Go HTTP app (md5 `d3695d80…`).
- Each container got 512 MiB memory (no extra swap), 1 CPU and 4096 pids.
- Readiness meant HTTP 200 with body `version=v1`, probed every 0.5 ms.
- Builds and image pulls were outside the timed section.
- Warmup runs were discarded. Engine order was randomised per round when engines were interleaved.

### Fresh start, measured inside the VM (equivalent work and isolation)

Docker: the benchmark driver ran as a container on Docker's host network and called the Engine API over `/var/run/docker.sock` (no CLI process), then probed the container's bridge IP. Station: the driver called the daemon's Unix socket and probed the bridge IP. Two alternating blocks of 100 runs per engine.

| Median (p99), ms | Docker | Station | Improvement |
|---|---:|---:|---:|
| Start → HTTP ready | 259.68 (295.94) | 15.66 (22.49) | 16.6× |
| Engine start call | 258.57 (294.96) | 9.32 (15.25) | 27.7× |
| Stop + remove | 222.03 (261.05) | 4.65 (7.77) | 47.7× |

### Fresh start from a Windows client (Relay's Windows path)

Docker: `docker.exe run -d -p 127.0.0.1:PORT:8080`, then `docker rm -f`. Station: daemon over TCP with a token, bridge network plus a published pool port. Both were probed from Windows on 127.0.0.1, 100 interleaved runs. The earlier measurement in [station-performance.md](station-performance.md) (Docker 451 ms, Station 776 ms) used Station's previous runtime with WSL host networking and a new forwarded port per start.

| Median (p99), ms | Docker | Station | Improvement |
|---|---:|---:|---:|
| Start → HTTP ready | 418.96 (446.50) | 18.95 (26.09) | 22.1× |
| Stop | 442.45 (486.29) | 5.48 (10.19) | 80.7× |

The first run of this test, before the pool fix, had a Station p95 of 802 ms. Ports were being replaced on every release, so containers received ports WSL had not forwarded yet. The pool now hands out its oldest port first and keeps returned ports.

### Density: 100 containers, 16 concurrent requests

| | Docker | Station |
|---|---:|---:|
| All 100 serving HTTP | 8,763 ms | 595 ms (680 ms in a second run) |
| All 100 stopped and removed | 10,874 ms | 175 ms |
| cgroup memory per container (median) | 1.29 MiB | 1.16 MiB |
| Engine processes, PSS, with 100 running | 653.2 MiB (dockerd, containerd and 102 shims: 104 processes) | 20.6 MiB (1 process) |

### Traffic switch under continuous load (Station only; no Docker equivalent)

Two running slots behind the per-app proxy and 1000 alternating swaps. Four keep-alive clients sent requests through the proxy for the whole run.

- Swap call median 1.28 ms, p99 2.86 ms.
- The switch was already live for the first request sent after every acknowledgement (1000/1000).
- 12,007 requests were sent during the swaps, with **0 failures**. Proxied request latency: median 0.80 ms, p99 2.30 ms.
- A warm rollback is the same operation, because the previous slot is still running.

### Before and after this work (Station only, inside the VM)

| Median, ms | Station before | Station after |
|---|---:|---:|
| Start → HTTP ready | 317.5 | 15.66 |
| Stop | 446 | 4.65 |

The old runtime spent 241 ms in four iptables lookups, each scanning about 50 Windows directories in `PATH` over 9P. It spent another 42–48 ms moving the veth into the namespace with `ip`, and called about 14 `ip`/`nsenter` processes at 1.7–5 ms each.

## Latency budget and the 500× target

The target was 500× faster than the 451 ms Docker baseline, which is 0.902 ms. **It is not met for a fresh start, and cannot be met by any engine for this app.** The median Station fresh start inside the VM was 15.66 ms:

| Phase | Median, ms | Bound by |
|---|---:|---|
| HTTP request + JSON to daemon | 0.60 | IPC |
| Record and snapshot lookup | 0.15 | engine |
| Overlay directories, network address | 0.99 | engine, tmpfs |
| cgroup create and apply limits | 0.48 | kernel (cgroupfs writes) |
| clone into cgroup with 6 namespaces | 1.13 | kernel |
| veth create in netns, bridge attach | 2.06 | kernel (rtnetlink, RCU) |
| init: network, overlay mount, pivot_root, mounts, seccomp → execve | 3.12 | kernel, plus the Go runtime start of the init re-exec (not separately measured) |
| save record | 0.19 | storage |
| **app's own start until it answers HTTP** | **6.42** | **application** |

By Amdahl's law, the app's own start-up is serial work no engine can remove. The same binary started with no isolation at all answered after a median of 6.0 ms. So even a zero-cost engine is capped at 451 / 6.0 ≈ 75× against the Windows Docker baseline, and at 259.7 / 6.0 ≈ 43× against Docker's in-VM API time. Station reaches 16.6× in the VM and 22–24× on the Windows path (451 / 18.95 = 23.8×). Its own overhead is about 9.3 ms. The remaining gains would come from three places:
- A netns/veth pool: about 2 ms, untested.
- A smaller non-Go init: saving unmeasured, untested.
- Checkpoint/restore of an already started app (CRIU): this removes the 6.4 ms app start, but carries the snapshot-safety rules (no stale credentials, keys or tenant state). Untested; CRIU is not installed here.

Warm operations are where large multipliers are possible. The traffic switch is 451 / 1.28 ≈ 352× the Docker fresh-start baseline. The sub-millisecond switch and rollback targets are **not met** at the median (1.28 ms under load, about 1.0 ms with less load in the validation run). The remaining cost is the HTTP call to the daemon, the durable record write on ext4 and the control-socket round trip.

Limits that come from the environment, not from Station:
- WSL2's localhost relay costs about 3.4 ms per connection, measured from Windows to a WSL listener. It takes up to about 1 s to start forwarding a new port.
- Docker Desktop and Station share the WSL2 kernel, so neither result represents native Linux.

## Compatibility matrix

| Relay feature | Docker | Station | Notes |
|---|---|---|---|
| Single-replica HTTP app, blue/green deploy | yes | yes | relayd uses the daemon socket on Linux and TCP + token on Windows |
| Resource limits (CPU, memory, pids), read-only root, tmpfs, user, cap drop | yes | yes | relayd now passes them to Station |
| Readiness checks | yes | yes | handled inside the daemon |
| Traffic switch, rollback to warm slot | yes | yes | measured above |
| Logs, stats, exec | yes | yes | exec is confined (see Security model) |
| Restart policies, daemon restart recovery | yes | yes | integration tests |
| Volumes | yes | named volumes only | integration test covers persistence, read-only mounts and reattachment; apps cannot mount host paths |
| Per-lane network isolation | yes | yes | integration test |
| Outbound internet from bridge containers | yes | needs IPv4 forwarding on the host | tested with NAT to a private peer |
| Replicas, scaling | yes | yes | integration test through relayd |
| TCP services, workers | yes | yes | integration test through relayd; no PROXY protocol or IP allowlist on TCP |
| Deploys, failed candidates and rollback under live traffic | yes | yes | integration test through relayd: 3,844 requests, 0 failed |
| UDP, TURN | yes | no | relayd refuses the deploy |
| Canary traffic split | yes | no | relayd refuses the deploy |
| PostgreSQL, MySQL, MongoDB, Redis companions | yes | yes | private only; integration test covers authentication, data and restart |
| RelayDB | yes | no | use Docker |
| Dockerfile builds without Docker | n/a | yes, performance not compared | tested through relayd, including cancellation |
| Registry pulls | yes | public images only | tested through relayd, including two first pulls at once; Station has no registry login |
| Checkpoint/restore | no | no | untested |
| Rootless | yes | partial, untested | |

## Readiness assessment and release gates

Station may become the default engine only when all of these hold. None of the measurements above changes the default:

1. Every Relay feature in the matrix is either supported on Station with an integration test, or routed to Docker automatically and visibly. **Not met**: UDP, TURN, canary traffic and RelayDB are not available. relayd refuses them with an error instead of switching to Docker by itself.
2. The native-Linux package (`station/bench/run-native-linux.sh`) has been run on at least one bare-metal host and one cloud VM, with the integration suite passing. **Not met**: not run yet; no native Linux was available.
3. A 72-hour soak test with restarts, OOM kills and daemon upgrades has run without leaks of cgroups, mounts, bridges or IP reservations. **Not met**: untested.
4. User namespaces are on by default, or a documented threat-model decision has been made against them. **Not met.**
5. A migration path from Docker exists that is explicit and reversible, never automatic, and keeps the original Docker resources until the user removes them. **Not met**: switching works in both directions and each engine keeps its data, but nothing copies databases between them.

## Troubleshooting

- `station network prune` — removes bridges and IP reservations no running container uses. Run it with the same `STATION_STATE_DIR`/`STATION_RUN_DIR` the daemon uses.
- **Two Station installs on one host**: bridge names include a hash of the state directory, and subnets already on the host are skipped, so installs no longer collide. A bridge created by an older build may still hold a 10.89.x.1/24 address; delete it once nothing uses it.
- **Windows can't reach a container**: check that the daemon reports `"publish"` in `GET /health` features. With an older daemon, relayd falls back to host networking.
- **`tmpfs ... not a directory`**: the tmpfs target's parent is a file in the image. runc fails the same way.
- **Readiness timeouts**: `POST /container/wait-ready` returns the exit code and the last log lines when the container exits early.
- **Traces**: `STATION_TRACE=1` on the daemon logs per-phase timings for every start and stop.

## Reproducing

- **WSL2 / in-VM**: build the Linux binaries (`GOOS=linux CGO_ENABLED=0 go build` in `station`, `station/cmd/stationbench`, `smoke-apps/bench-app`), start a daemon with a private `STATION_STATE_DIR`, `STATION_RUN_DIR` and `STATION_SOCKET`, and run `stationbench -compare station -net bridge -memory 512m -cpus 1 -pids 4096 -expect version=v1`. For Docker, build `FROM scratch` images of the app and the driver, then run the driver with `docker run --rm --network host --pid host --cap-add SYS_PTRACE -v /var/run/docker.sock:/var/run/docker.sock … -compare docker-api`.
- **Native Linux**: `sudo station/bench/run-native-linux.sh` builds everything, runs the integration suite (`ALPINE_TARBALL=…`) and every scenario against Station and, when installed, Docker, Podman and crun, then removes what it created. Results come out as JSON, CSV, `host.txt`, `summary.md` and SVG charts.
- **Deployments, crashes and access rules through relayd**: [`tests/native`](../tests/native/README.md), which also has the 72-hour soak test.
- **Summary and charts**: `python station/bench/report.py <results-dir>`.
