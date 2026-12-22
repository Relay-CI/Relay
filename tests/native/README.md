# Validation on native Linux

`validate.py` runs a real relayd with Docker and Station lanes and checks deployments, rollbacks, access rules, crashes, databases, limits and cancellation under traffic. It uses its own data, ports and lane names.

relayd prunes images in the Docker daemon it uses and owns the container name `relay-global-proxy`. So never point the test at a Docker daemon that matters. Use one of these:

| Machine | Command |
|---|---|
| Runs Relay or other containers | `sandbox.sh`: a privileged container with its own Docker daemon, storage and network |
| Disposable VM | `sudo python3 validate.py check WORKDIR --disposable` |
| GitHub | the **Native Linux validation** workflow |

`sandbox.sh` shares the kernel, CPU, memory and disk of the host. `SANDBOX_CPUS` (default 2) and `SANDBOX_MEMORY` (default 4g) cap CPU and memory. Disk use is not capped. A privileged container can affect its host, so on a production server get approval first.

## Run it

Go 1.25, Docker and Bash are needed to build. You can build on another machine and copy this directory.

```bash
bash tests/native/build.sh
bash tests/native/sandbox.sh check          # about 10 minutes, results in sandbox-results/
```

## 72-hour soak test

```bash
SANDBOX_CPUS=2 SANDBOX_MEMORY=4g bash tests/native/sandbox.sh soak --hours 72
bash tests/native/sandbox.sh status         # progress
bash tests/native/sandbox.sh report         # report so far, also saved in sandbox-results/
bash tests/native/sandbox.sh stop           # pause; the same soak command continues
bash tests/native/sandbox.sh remove         # delete the container and its volume
```

It runs in the container, so you can log out. Every cycle deploys, rolls back, scales, restarts and kills relayd, the Station daemon and the edge proxies, with traffic running, and counts the acknowledged database writes. Each step is written to disk at once. After a host reboot, run the soak command again: it continues from the saved time and first checks the databases.

On a disposable VM, without the sandbox, as a service that also continues after a reboot:

```bash
sudo systemd-run --unit=relay-soak -p Restart=on-failure -p RestartSec=30 -p RestartPreventExitStatus=3 \
  python3 "$PWD/tests/native/validate.py" soak /var/lib/relay-soak --disposable --hours 72
```

Exit status 3 means that the test finished and failed. A transient unit is gone after a reboot. Run the same command again to continue.

The report fails on any failed step, any failed request during live operations, or a metric that grew by more than a quarter between the second and the last fifth of the run. Metrics cover memory and open files of each engine, processes, zombies, network devices, firewall rules, mounts, cgroups, containers, volumes, images and disk.

## Engine benchmark

Start and removal times with latency percentiles come from `station/bench/run-native-linux.sh`. See [Station engine](../../docs/station-engine.md#reproducing).
