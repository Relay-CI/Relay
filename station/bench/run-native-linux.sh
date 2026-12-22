#!/usr/bin/env bash
# For disposable Linux hosts only. Never points Station at installed state.
# sudo env ENGINES=station,docker MODE=all ITERATIONS=100 DENSITY=100 bash run-native-linux.sh [new-output-dir]
set -euo pipefail
umask 077
die() { echo "$*" >&2; exit 1; }
[[ $(id -u) == 0 && -f /sys/fs/cgroup/cgroup.controllers ]] || die "root and unified cgroup v2 required"
for t in unshare nsenter ip python3 sha256sum; do command -v "$t" >/dev/null || die "missing dependency $t"; done
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${1:-$HERE/results/native-$STAMP}
ITER=${ITERATIONS:-100}
SWAP_ITER=${SWAP_ITERATIONS:-1000}
DENSITY=${DENSITY:-100}
MODE=${MODE:-all}
WORKLOAD=${WORKLOAD:-go}
PRECOMPILE=${PYTHON_PRECOMPILE:-0}
case "$WORKLOAD" in go|python|node) ;; *) die "unknown workload";; esac
ENGINES=${ENGINES:-station}
SOAK=${SOAK_SECONDS:-0}
for v in "$ITER" "$SWAP_ITER" "$DENSITY"; do [[ $v =~ ^[1-9][0-9]{0,5}$ ]] || die "invalid count"; done
[[ $SOAK =~ ^(0|[1-9][0-9]{0,5})$ ]] && (( DENSITY<=1000 && SOAK<=604800 && SWAP_ITER<=100000 && ITER<=100000 )) || die "invalid size"
case "$MODE" in all|cycle|fresh|density|swap) ;; *) die "invalid mode";; esac
want() { [[ ",$ENGINES," == *",$1,"* ]]; }
[[ $ENGINES =~ ^(station|docker|podman|crun|runc)(,(station|docker|podman|crun|runc))*$ ]] && want station || die "select station and optional docker,podman,crun,runc"
for t in docker podman crun runc; do
  want "$t" || continue
  command -v "$t" >/dev/null || die "missing $t"
  if [[ $MODE == swap || ( $MODE == density && $t != docker ) ]]; then die "$MODE unsupported with $t"; fi
done
if want docker; then
  unset DOCKER_CONTEXT
  export DOCKER_HOST=unix:///var/run/docker.sock
  docker info >/dev/null || die "local Docker unavailable"
fi
if [[ ${RESUME:-0} == 1 ]]; then
  [[ -d $OUT && ! -L $OUT && $(stat -c %u:%a "$OUT") == 0:700 && -f $OUT/bench-config ]] || die "resume requires a root-owned private run directory"
else
  mkdir -m 700 -- "$OUT" || die "use a new result directory"
fi
OUT=$(realpath "$OUT")
WORK=$(mktemp -d /tmp/station-bench-XXXXXX)
TAG=relay-bench-app:$(cat /proc/sys/kernel/random/uuid)
export STATION_CGROUP_PARENT=station-bench-${TAG#*:}
export STATION_PROXY_BIND=127.0.0.1 STATION_TCP=0 STATION_EGRESS=0
export STATION_STATE_DIR=$WORK/state STATION_RUN_DIR=$WORK/run STATION_SOCKET=$WORK/station.sock
unset STATION_SOCKET_GROUP STATION_TOKEN_FILE
DAEMON_PID=""
images=()
cleanup() {
  set +e
  if [[ -n $DAEMON_PID && $(readlink "/proc/$DAEMON_PID/exe") == "$(realpath "$(command -v unshare)")" ]]; then
    # The waiting unshare process forwards TERM to PID 1, which
    # ignores it. Killing this private supervisor triggers --kill-child.
    kill -KILL "$DAEMON_PID" 2>/dev/null
    wait "$DAEMON_PID" 2>/dev/null
  fi
  for e in "${images[@]}"; do "$e" rmi "$TAG" || echo "check test tag $TAG" >&2; done
  for cg in /sys/fs/cgroup/"$STATION_CGROUP_PARENT"/*/ /sys/fs/cgroup/"$STATION_CGROUP_PARENT"; do
    [[ ! -d $cg ]] || rmdir "$cg" || echo "residual benchmark cgroup $cg" >&2
  done
  rm -rf -- "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
mkdir -p "$WORK/bin" "$WORK/state/snapshots" "$WORK/run"
if [[ -n ${PREBUILT:-} ]]; then
  for b in station stationbench station.test bench-app; do install -m 0755 "$PREBUILT/$b" "$WORK/bin/$b"; done
else
  (cd "$REPO/station"; export CGO_ENABLED=0; go build -o "$WORK/bin/station" .; go build -o "$WORK/bin/stationbench" ./cmd/stationbench; go test -c -o "$WORK/bin/station.test" .)
  (cd "$REPO/smoke-apps/bench-app"; CGO_ENABLED=0 go build -o "$WORK/bin/bench-app" main.go)
fi
# Refuse older binaries which could reconcile a live installation's cgroups.
grep -aq STATION_CGROUP_PARENT "$WORK/bin/station" || die "requires isolated cgroup parent support"
{
  echo "$WORKLOAD $PRECOMPILE $ENGINES $MODE $ITER $SWAP_ITER $DENSITY $SOAK"
  (cd "$WORK/bin"; sha256sum *)
  sha256sum "$0"
  if [[ $WORKLOAD != go ]]; then sha256sum "$HERE/$WORKLOAD-http."*; fi
} > "$WORK/config"
if [[ ${RESUME:-0} == 1 ]]; then
  cmp "$WORK/config" "$OUT/bench-config" || die "configuration or binary mismatch"
else
  cp "$WORK/config" "$OUT/bench-config"
fi
{
  echo "git: $(git -C "$REPO" rev-parse HEAD 2>/dev/null || echo unavailable)"
  echo "date_utc: $STAMP workload: $WORKLOAD python_precompile: $PRECOMPILE"
  (cd "$REPO"; find station smoke-apps/bench-app -type f \( -name '*.go' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.sh' -o -name '*.py' \) -print0 | sort -z | xargs -0 sha256sum | sha256sum | sed 's/^/source sha256 /')
  uname -srmv
  grep PRETTY_NAME /etc/os-release || true
  lscpu || true
  grep -E 'MemTotal|SwapTotal' /proc/meminfo
  cat /sys/fs/cgroup/cgroup.controllers
  systemd-detect-virt || true
  for t in go docker podman crun runc ctr criu; do if command -v "$t" >/dev/null; then "$t" --version 2>/dev/null || "$t" version || true; fi; done
  echo "Snapshot storage: $(stat -f -c %T "$WORK")"
  echo "Prepared image and engine setup excluded from startup samples. PSS aggregates matching process names visible on the benchmark host."
} | tee "$OUT/host-$STAMP.txt"
SNAP=$WORK/state/snapshots/relay-bench
mkdir -p "$SNAP"/{dev,etc,proc,tmp}
cp "$WORK/bin/bench-app" "$SNAP/app"
echo '{"cmd":["/app"],"env":{"APP_VERSION":"v1"},"port":8080,"workdir":"/"}' > "$SNAP/station-manifest.json"
# A private namespace owns every Station bridge including station0. Kernel
# teardown also kills proxy children if the driver is interrupted.
isolated=(unshare --net --pid --fork --kill-child --mount-proc bash -ec 'ip link set lo up; exec "$@"' bash)
if [[ -n ${ALPINE_TARBALL:-} ]]; then
  mkdir -p "$WORK/it/alpine"
  tar --no-same-owner -xzf "$ALPINE_TARBALL" -C "$WORK/it/alpine"
  echo '{"cmd":["/bin/sh"],"env":{},"workdir":"/"}' > "$WORK/it/alpine/station-manifest.json"
  cp -a "$SNAP" "$WORK/it/relay-bench"
  (cd "$WORK"; STATION_IT=1 STATION_IT_SNAPSHOTS=$WORK/it "${isolated[@]}" "$WORK/bin/station.test" -test.v -test.run Integration 2>&1 | tee "$OUT/integration-$STAMP.txt")
else
  echo "untested: integration suite (supply trusted ALPINE_TARBALL)" | tee "$OUT/integration-$STAMP.txt"
fi
# Copy only runtime files from the trusted system installation. Never
# archive home directories, project trees or a local virtual environment.
if [[ $WORKLOAD != go ]]; then
  runtime=/usr/bin/node
  if [[ $WORKLOAD == python ]]; then
    runtime=/usr/bin/python3
    install -m 0755 "$HERE/python-http.py" "$SNAP/app"
    stdlib=$("$runtime" -ISB -c 'import sysconfig; print(sysconfig.get_path("stdlib"))')
    [[ $stdlib =~ ^/usr/lib/python3[.][0-9]+$ ]] || die "requires a distribution Python under /usr/lib"
    mkdir -p "$SNAP$stdlib"
    (cd "$stdlib"; tar --exclude=site-packages --exclude=dist-packages --exclude=__pycache__ --exclude=test -cf - .) | tar -xf - -C "$SNAP$stdlib"
    if [[ $PRECOMPILE == 1 ]]; then
      # Include bytecode generation in preparation, never in readiness.
      (time "$runtime" -ISB -m compileall -q --invalidation-mode checked-hash -s "$SNAP" -p / "$SNAP$stdlib") 2>&1 | tee "$OUT/compile-$STAMP.txt"
    fi
  else
    install -m 0755 "$HERE/node-http.js" "$SNAP/app"
  fi
  sed -i 's/\r$//' "$SNAP/app"
  [[ -x $runtime ]] || die "missing system runtime $runtime"
  "$runtime" --version | tee "$OUT/runtime-$STAMP.txt"
  install -D -m 0755 "$runtime" "$SNAP$runtime"
  { ldd "$runtime"; if [[ $WORKLOAD == python ]]; then ldd "$stdlib"/lib-dynload/*.so; fi; } |
    awk '$2=="=>" && $3 ~ /^\// {print $3} NF >= 2 && $1 ~ /^\// {print $1}' | sort -u |
    while read -r lib; do
      [[ $lib == /lib/* || $lib == /lib64/* || $lib == /usr/lib/* ]] || die "non-system library $lib"
      install -D -m 0755 "$lib" "$SNAP$lib"
    done
fi
(cd "$SNAP"; find . -type f -print0 | sort -z | xargs -0 sha256sum | sha256sum) > "$WORK/workload.sha256"
if [[ ${RESUME:-0} == 1 ]]; then
  cmp "$WORK/workload.sha256" "$OUT/workload.sha256" || die "workload changed"
else
  cp "$WORK/workload.sha256" "$OUT/workload.sha256"
fi
"${isolated[@]}" "$WORK/bin/station" daemon --port-file="$WORK/daemon.port" > "$OUT/daemon-$STAMP.log" 2>&1 &
DAEMON_PID=$!
for _ in $(seq 100); do [[ -S $WORK/station.sock ]] && break; sleep 0.05; done
[[ -S $WORK/station.sock ]] || die "daemon startup failed"
B=("$WORK/bin/stationbench" -daemon "unix:$WORK/station.sock" -image relay-bench -expect version=v1 -memory 512m -cpus 1 -pids 4096 -iterations "$ITER" -warmup 5 -count "$DENSITY" -parallel 16)
S=(nsenter --target "$DAEMON_PID" --net "${B[@]}" -net bridge)
mkdir "$WORK/image"
cp -a "$SNAP" "$WORK/image/rootfs"
printf 'FROM scratch\nCOPY rootfs/ /\nENV APP_VERSION=v1\nCMD ["/app"]\n' > "$WORK/image/Dockerfile"
for e in docker podman; do
  want "$e" || continue
  "$e" build -q -t "$TAG" "$WORK/image"
  images+=("$e")
done
for e in crun runc; do
  want "$e" || continue
  mkdir "$WORK/$e"
  cp -a "$SNAP" "$WORK/$e/rootfs"
  (cd "$WORK/$e"; "$e" spec; python3 - <<'PY'
import json
c=json.load(open("config.json"))
c["process"].update(args=["/app"],terminal=False)
c["linux"]["namespaces"]=[n for n in c["linux"]["namespaces"] if n["type"]!="network"]
c["linux"]["resources"].update(memory={"limit":512<<20,"swap":512<<20},cpu={"period":100000,"quota":100000},pids={"limit":4096})
json.dump(c,open("config.json","w"))
PY
  )
done
elapsed=0
for prior in "$OUT"/cycle-*/completed-seconds; do
  [[ -f $prior ]] || continue
  read -r n < "$prior"
  [[ $n =~ ^[0-9]{1,8}$ ]] || die "invalid progress"
  elapsed=$((elapsed+n))
done
start=$SECONDS
cycle=0
while (( SOAK==0 || elapsed+SECONDS-start<SOAK )); do
  cycle=$((cycle+1))
  d=$OUT
  if (( SOAK>0 )); then d=$(mktemp -d "$OUT/cycle-$STAMP-XXXXXX"); fi
  before=$SECONDS
  available=$(awk '/MemAvailable:/{print $2}' /proc/meminfo)
  if [[ $MODE == density || $MODE == all ]]; then
    reserve=32768
    if [[ $WORKLOAD != go ]]; then reserve=131072; fi
    (( available>1048576+DENSITY*reserve )) || die "insufficient memory for density"
  fi
  (( available>524288 && $(df -Pk "$OUT" | awk 'END{print $4}')>524288 )) || die "low memory or disk space"
  run() {
    local name=$1
    shift
    "$@" -out "$d/$name.json" 2>&1 | tee "$d/$name.txt" || { python3 "$HERE/report.py" "$d"; die "failed $name"; }
  }
  fresh() {
    case "$1" in
      station) run station-fresh "${S[@]}";;
      docker) run docker-fresh "${B[@]}" -compare docker-api -docker-image "$TAG";;
      podman) run podman-fresh "${B[@]}" -compare podman -docker-image "$TAG";;
      crun|runc) run "$1-oci-shared-net" "${isolated[@]}" "${B[@]}" -compare "$1" -bundle "$WORK/$1";;
    esac
  }
  if [[ $MODE == fresh || $MODE == all || $MODE == cycle ]]; then
    IFS=, read -r -a order <<< "$ENGINES"
    for (( i=0; i<${#order[@]}; i++ )); do fresh "${order[(i+cycle-1)%${#order[@]}]}"; done
  fi
  if [[ $MODE == swap || $MODE == all || $MODE == cycle ]]; then
    run station-swap "${S[@]}" -scenario swap -iterations "$SWAP_ITER" -warmup 20
  fi
  if [[ $MODE == density || $MODE == all ]]; then
    run station-density "${S[@]}" -scenario density
    if want docker; then run docker-density "${B[@]}" -scenario density -compare docker-api -docker-image "$TAG" -timeout 120s; fi
  fi
  python3 "$HERE/report.py" "$d" >/dev/null
  echo "$((SECONDS-before))" > "$d/completed-seconds"
  if (( SOAK==0 )); then break; fi
done
echo "Results in $OUT"
