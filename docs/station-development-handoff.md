# Station development handoff

21 December 2026. Docker remains default. No installs, commits or pushes.

Recovery copy in ..\Relay-recovery-20261221-202026 (72,580 files, zero errors). Working binaries and raw runs in sibling Relay-station-work\codex-202026. Private Ubuntu scratch ~/station-dev/cdx202026. The prior after/state/snapshots was copied, never edited. WSL only.

- Runtime changes in station/{bluegreen,daemon_linux,proxy_lock_*,proxy_pool,spawn_linux,exec_linux,cgroup_linux,network_linux,oci,volumes}.go. Route generation CAS, sync and exact acknowledgement, TCP and pool support, init/network overlap, thread-pinned exec, private test cgroups, confined layer extraction. Station now needs Go 1.25 for os.Root.
- relayd Station adapter, launcher, analytics and dashboard sources changed. relay-client bench and station-tools, station/bench native runner and DB harness added.
- Original root suite passed 17/17. WSL scratch rollout passed with replicas, scale down, TCP and worker after conditional Vite tmpfs fix. Named volume tests passed. Original code on this run measured 21.024 ms at 100 starts and 1.70 ms at 1,000 swaps. Docker API 299.258 ms, 12.037 s density 100. New fsync substantially slows WSL swaps. Windows samples in windows.json. Files marked base are a rebuild of the uncommitted handover. No bare-metal or 72-hour claims.
- In progress: rerun OCI database suite after sticky-mode fix, harden Dockerfile RUN and copy, verify proxy concurrency/failure behavior, measure final binaries and package. No production workloads changed. Baseline and Windows drivers finished. Private DB tests may still be running.
- Open gates include default user namespaces, full companion integration, arbitrary stack compatibility, native and sustained validation, live migration, protection against untrusted builds and performance regression review.
