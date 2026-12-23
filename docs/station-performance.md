# Station performance and compatibility

[Relay](https://relayd.run) · [Get started](https://relayd.run/get-started) · [Agent reference](https://relayd.run/docs/agent)

## Cold builds and source edits

Station downloads up to three image layers at once, checks their digests and extracts them in order. During an uncached `RUN`, Station can fetch the next stage's independent base image while the current stage installs dependencies or compiles.

For Go projects, keep the module files ahead of the source copy so a code edit can reuse downloaded modules. Relay generates this layout for the default Station Go buildpack. For a custom Dockerfile, this example assumes a root Go module with a committed `go.sum` and a main package in the project root.

```dockerfile
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/app .
FROM alpine:3.22
COPY --from=build /out/app /app
USER 65532:65532
ENTRYPOINT ["/app"]
```

Look for `[build] reusing Go compiler cache` after editing source. Station saves the first successful compile's cache when a simple `go build` ends an intermediate stage running as root with the default cache path. Later builds use private copies of changed cache files. A changed dependency layer, build command, or base image starts a new cache. Explicit cache mounts remain private to one build. The compiler cache shares the `STATION_BUILD_CACHE_MB` budget with build layers.

### Across measurements on December 23, 2026

On Docker Desktop with four CPUs and a 5 GB memory limit, three cold builds per version started with separate, empty Station state directories. Each timing covers `station build-dockerfile` through image creation, including public registry and Go module downloads. Network speed varied between runs.

| Cold build | Median | Individual times |
| --- | ---: | --- |
| Before parallel downloads | 66.61 s | 66.61, 88.43, 57.87 s |
| With parallel downloads | 50.68 s | 50.68, 48.20, 97.19 s |

All six binaries had the same SHA-256 digest. The median fell by 24%, though the slowest run used parallel downloads. Three runs per version give a local comparison with substantial variation.

In a separate [warm deployment test](../STATION_PROGRESS.md#go-rebuilds-on-docker-desktop), five Go edits took 2.35 s at the median and five asset-only edits took 1.13 s. Those timings include rollout and readiness.

## Choosing an engine

Use `relay deploy --engine station` for one lane. Set `RELAY_DEFAULT_ENGINE=station` on relayd to try Station as the default on a test server. Existing lane settings and explicit CLI or project engine choices still take precedence. To let the agent decide, omit the engine from both local configuration files. Docker remains the default without this setting.

Upgrade relayd, Station and the WSL Linux sidecar together. Restart any old Station daemon before testing. The agent now uses the installed path `/usr/local/bin/station`. It asks that daemon to check Linux processes and probe their HTTP endpoints. Set `readiness_path` in `relay.config.json` to require a 2xx response. Without a path, any HTTP response from the candidate counts.

Station cannot yet replace Docker across Relay. UDP, TURN, canary traffic and RelayDB still need Docker. The [compatibility matrix](station-engine.md#compatibility-matrix) has the details, and [Station engine](station-engine.md) has the current measurements. The ones below are from an earlier build. Linux Station metrics cover the main process, excluding children and network and storage totals. CPU and memory sampling does not enforce resource caps. Operations keeps up to 30 samples in the open tab. It flags missing live processes, missing measurements, memory usage at or above 85% of a reported limit, and server error rates of at least 1%.

## Measurements on December 21, 2026

Windows, AMD Ryzen 9 5900HX, Ubuntu on WSL2, Docker Desktop 4.103.0 with Docker Engine 29.10.2. All timings below are milliseconds. Each launch used the same statically compiled Go HTTP app. The timer stopped on HTTP 200 with the expected body. Builds, downloads and cleanup were outside the timed section.

| Workload | Median | Scope |
| --- | ---: | --- |
| Docker fresh port | 451.01 | Windows Docker CLI, prebuilt scratch image, published localhost port |
| Station fresh port | 776.34 | Windows client, persistent Station daemon, WSL host networking, new forwarded port |
| Station existing proxy | 31.45 | Start a new container, check HTTP inside WSL, swap the route, verify the body via the existing proxy |
| Station snapshot publication before | 26.507 | Linux, hard links for 1,000 files |
| Station snapshot publication after | 0.03356 | Linux, same-filesystem directory rename |

**A 500× speedup over Docker would require 0.902 ms or less** on this fresh-port test. Station's fastest measured daemon launch response alone took 7.06 ms. The median time through the new Windows port was 1.72× Docker's. This rules out the target for this workload and build. It does not establish a universal limit. A single multiplier for overall quality has no defined unit. Compare compatibility, failure recovery, CPU, memory and latency separately.

The 790× improvement applies only to publishing an already built snapshot on Linux, relative to Station's old method. Windows filesystem medians were 828.24 and 1.67 ms. Application compilation, network setup, health checks and proxy routing still take time. The existing-proxy measurement has no equivalent Docker baseline here. It stops the prior fixture between samples and does not measure uninterrupted traffic or an entire Relay deployment.

### Raw samples

Ten measured pairs after one warmup, alternating launch order. Each new port was checked with a 10 ms connection timeout, 500 ms response timeout and 5 ms retries. Different control clients and networking paths make this a comparison of these two Windows workflows. A first attempt using the Station CLI instead of the daemon timed out on the fifth measured pair. A preliminary daemon run using a 500 ms connect timeout produced medians of 1,033.48 ms for Station and 574.34 ms for Docker.

```text
Docker   506.43 457.29 445.37 441.30 442.07 463.68 479.13 451.71 450.31 439.31
Station  579.80 760.46 921.23 760.43 929.56 761.91 854.92 780.25 907.99 772.42
Proxy     47.70  27.25  30.33  47.94  42.08  28.21  30.82  32.07  24.14  38.69
```

## Reproduce

Use a disposable test workspace with free ports. Both scripts start and stop test containers. Use a dedicated Station daemon and store because the startup test reserves the app name `bench`. The daemon and Docker image remain available for repeated runs.

1. Build a static Linux executable from `smoke-apps/go-basic/main.go` using `CGO_ENABLED=0 GOOS=linux go build -o app smoke-apps/go-basic/main.go`. Build the Linux Station executable in the station module.
2. In a new WSL directory put the Station executable at `station`, the executable app at `rootfs/app`, and this Dockerfile at `Dockerfile`. Build the Docker image from the same executable and Dockerfile with `docker build -f Dockerfile -t relay-bench rootfs` on the Docker host.

   ```dockerfile
   FROM scratch
   COPY app /app
   ENTRYPOINT ["/app"]
   ```

3. In that dedicated WSL directory run `sudo env TMPDIR="$PWD" ./station daemon --port-file="$PWD/daemon.port"`. Use the printed port and absolute WSL directory in the Windows commands below.

   ```powershell
   python smoke-apps/bench-startup.py --directory $dir --daemon $port --image relay-bench
   python smoke-apps/bench-rollout.py --directory $dir --daemon $port
   ```

4. For publication only, run `go test -run '^$' -bench BenchmarkPublish -benchtime=10x -count=3` in the station module. The benchmark excludes fixture creation, resetting and cleanup.
5. For a native Linux integration check, build the relayd tests with `go test -c -o relayd.test .` in the relayd module. In an isolated Linux network namespace with loopback up, run the test as root with `RELAY_TEST_STATIC_HTTP` and `RELAY_STATION_BIN` set to the two absolute binary paths. Use `./relayd.test -test.run TestStationLinuxRollout -test.v`. It exercises the build, private bridge, readiness, proxy, live memory sampling and teardown.
