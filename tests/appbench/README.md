# Application benchmark: Docker next to Station

Runs one real application on both engines, behind a real relayd, and compares them while the application works. Startup and removal benchmarks are in [`station/bench`](../../station/bench/README.md). Functional checks are in [`tests/native`](../native/README.md).

## Run it

Needs Docker, Go and Bash on the machine that runs the test.

```bash
cd tests/appbench
bash run.sh start apps/across.json /path/to/Across --reps 5 --seconds 2   # about 1 hour, returns at once
bash run.sh status              # look rarely: this uses the server's CPUs
bash run.sh wait
bash run.sh collect results/NAME
cp apps/across.json results/NAME/app.json
python3 report.py results/NAME  # report.md and summary.csv
bash run.sh remove              # the container and its volume, nothing else
```

A repeated `start` continues after the last saved measurement. For a quick look, add `--reps 2 --seconds 1 --phases session --only 'full/profile'`.

## What it isolates

Everything runs in one privileged container with its own Docker daemon, Station daemon, relayd, Caddy, storage and network. It publishes no ports, uses `.localhost` names and copies only the files that the profile names, never `.env` files or local databases. relayd changes the global proxy of the Docker daemon it uses and prunes its images, so never point `bench.py` at a daemon that matters. It refuses to run outside the container.

| | |
|---|---|
| CPU | The server side uses CPUs 0-3. The load generator uses 4-11. Change them with `--server-cpus` and `--load-cpus`, and `BENCH_CPUS` for the container |
| Same build | Each engine builds from the same source. The run records whether the binary, database version and settings, rows, limits, CPU set and seccomp mode are identical |
| Order | The first engine alternates per measurement and per repetition. Only one load runs at a time |
| Warm-up | Repetition 0 is discarded, and so is the first 0.5 s of each HTTP run |
| Abort | The run stops when available memory falls below `--min-free-mb`, memory pressure passes `--max-memory-pressure`, or a `--canary URL` is slower than `--canary-factor` times its baseline three times in a row |

**Do not run it on a production server that lacks spare capacity.** It takes about 1.5 GB of memory plus a compile. It loads the server CPUs fully, and the guard only reacts within a few seconds. `--canary` is for shared test machines.

## Routes

| Route | Path of a request |
|---|---|
| `direct` | generator, app container address |
| `edge`, edge mode | generator, edge proxy (nginx or Station), app |
| `full`, edge mode | generator, Caddy with TLS, edge proxy, app |
| `full`, session mode | generator, Caddy with TLS, edge proxy, relayd, app |

The generator runs on the same machine, so results hold no real network. WebRTC runs use two real peers in the generator. Only their signalling passes the app. ICE, DTLS and media go straight between the peers, so these runs say nothing about media or TURN performance.

## Reading the results

`report.py` compares engines within a repetition and gives a 95% interval. With about 100 comparisons, expect a few false differences. Trust patterns, not single rows. CPU comes from cgroups for containers and relayd, and from `/proc` (10 ms resolution) for Docker's processes, the Station daemon and its proxies. Kernel network work is charged to whichever process triggers it, partly the generator. Memory is proportional set size.

## Another application

Add a profile to `apps/`. `files` are copied from the source directory, which needs a `relay.json` and `relay.config.json` as for any deploy. `http` lists requests: `path`, `method`, `body`, `auth`, `expect`, `rate`, and `sweep` for the connection counts. `{user}`, `{conv}` and `{n}` are replaced.

The seeding, bearer tokens and the `scenarios` and `hold` tests are written for Across in `loadgen/across.go`. An application without PostgreSQL also needs changes in `AppLane.refresh` and the `facts` in `bench.py`.
