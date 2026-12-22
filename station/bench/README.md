# Running Relay benchmarks

Use a disposable Linux machine with cgroup v2, namespace support, a trusted source checkout, root, util-linux, iproute2, Python 3 and GNU coreutils. Build with the Go version required by station/go.mod, or set PREBUILT to a trusted directory with station, station.test, stationbench and bench-app for that Linux architecture. Never use this harness with a production daemon or an untrusted image. The integration suite accepts a trusted Alpine minirootfs tarball.

From the repository root, use a fresh output directory for each run.

```sh
sudo env ALPINE_TARBALL=/root/alpine-minirootfs.tar.gz ENGINES=station,docker MODE=all ITERATIONS=100 SWAP_ITERATIONS=1000 DENSITY=100 bash station/bench/run-native-linux.sh /root/station-run
sudo relay bench --compare station,docker,podman,runc,crun --iterations 100 --out /root/fresh
sudo relay bench --workload python --iterations 50 --out /root/python
sudo env PYTHON_PRECOMPILE=1 relay bench --workload python --iterations 50 --out /root/python-bytecode
sudo relay bench --warm --iterations 10000 --out /root/switch
sudo relay bench --density 50 --out /root/density
sudo relay bench --soak 72h --iterations 100 --out /root/soak
sudo relay bench --soak 72h --iterations 100 --out /root/soak --resume
```

For a CLI installed outside this checkout set RELAY_BENCH_SCRIPT to the absolute trusted path of run-native-linux.sh. The wrapper uses Node.js. Both entry points produce JSON and CSV, Markdown, HTML and startup SVG when applicable. Build, image preparation and daemon initialization are excluded from startup latency. Read bench-config, workload.sha256 and host files alongside reports. The source fingerprint describes inputs visible at run time. Binary hashes identify the actual executables if built elsewhere.

The default CLI workload serves HTTP from a statically compiled Go binary. Python uses the distribution standard library under /usr/lib and /usr/bin/python3. Node requires a self-contained /usr/bin/node with system shared libraries. Distribution builds requiring additional JavaScript resources may not work. Neither workload downloads packages. Docker uses its local Unix socket. Podman includes command invocation and loopback publication. OCI runtimes share their driver's isolated network namespace and omit bridge setup. Results from those modes measure different work. Engines run in blocks, rotating the first engine on each soak cycle. --warm measures switching between two running Station instances. confirmed_http includes the entire first verified response, while total measures through the issue time of the first successful probe. Failures return nonzero after writing results where possible.

A soak alternates fresh starts and swaps against the same daemon. Completed cycles count toward the requested duration. Resume verifies configuration and binary hashes, starts a new daemon and preserves interrupted cycle output. This checks repeated lifecycle behavior only. It does not simulate upgrades, failures or validate the full release soak gate. Monitor available space, especially for raw samples and logs. PSS, USS and RSS aggregate matching process names on the host. Use a dedicated host and inspect baseline counts to prevent unrelated workloads from contaminating comparisons. Memory safety checks are estimates, never reservations.

