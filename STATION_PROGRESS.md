# Station progress and handover

Updated 22 December 2026. Docker is still the default engine and Station is opt-in. Nothing has been committed, pushed, installed or published.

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

More new tests: `station/lifecycle_leak_linux_test.go`, `relayd/station_release_linux_test.go`, and a drop-policy case in `station/network_egress_linux_test.go`.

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

## Not done and known limits

- Not available on Station, refused by relayd with an error: UDP, TURN, canary traffic, RelayDB, PROXY protocol, IP allowlist on TCP.
- Not tested in this session: Windows end-to-end path with the new binaries (port pool, token), registry pulls, deploy cancellation through relayd, a real host reboot, database backup and restore (passed earlier, code unchanged), upgrade over a running older install.
- Container records are not flushed to disk unless `STATION_FSYNC=1`. A power cut within seconds of a start can lose the record.
- A route whose two journal slots are both damaged keeps serving but cannot switch. The next `/proxy/start` replaces it.

## Release blockers

1. No run on native Linux, on bare metal or a cloud VM (`station/bench/run-native-linux.sh`), including next to a real Docker daemon.
2. No 72-hour soak test.
3. User namespaces are off by default, and no decision on that is documented.
4. No migration path from Docker, and the unavailable features above.

## Next steps

1. Run the native Linux package on a VM with Docker installed, and check the firewall advice there.
2. Test the Windows path end to end with the new build.
3. Start the soak test, using `chaos.py` and `chaos2.py` as the load.
4. Add relayd tests for cancellation and for replacing a proxy started by an older release.
5. Optional speed work: a smaller init binary (at most 1.5 ms of 12).
