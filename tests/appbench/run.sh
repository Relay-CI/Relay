#!/usr/bin/env bash
# Benchmark an application on Docker and on Station inside one disposable container.
#
#   run.sh start APP_PROFILE SOURCE_DIR [bench.py options]    builds, starts, returns at once
#   run.sh status | wait | collect DIR | shell | stop | remove
#
# The container has its own Docker daemon, Station, relayd, Caddy, network and
# storage. It publishes no ports. BENCH_CPUS and BENCH_MEMORY cap what it takes.
set -euo pipefail
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
native() { if command -v cygpath >/dev/null; then cygpath -m "$1"; else printf '%s' "$1"; fi; }
name=${BENCH_NAME:-relay-appbench}
cmd=${1:?start, status, wait, collect, shell, stop or remove}; shift || true
inside() { docker exec "$name" "$@"; }
case $cmd in
  build)
    out=$(native "$PWD/bin"); mkdir -p bin
    export GOOS=linux GOARCH=${GOARCH:-$(go env GOHOSTARCH)} CGO_ENABLED=0
    (cd loadgen && go build -trimpath -o "$out/loadgen" .) & a=$!
    (cd ../../station && go build -mod=mod -trimpath -o "$out/station" .) & b=$!
    (cd ../../relayd && go build -trimpath -o "$out/relayd" .) & c=$!
    wait $a; wait $b; wait $c;;
  start)
    profile=${1:?application profile}; source=${2:?source directory}; shift 2
    "$BASH" ./run.sh build
    if ! docker container inspect "$name" >/dev/null 2>&1; then
      docker run -d --privileged --name "$name" --label relay-appbench=1 --cpuset-cpus "${BENCH_CPUS:-0-11}" --memory "${BENCH_MEMORY:-5g}" \
        --memory-swap "${BENCH_MEMORY:-5g}" -e DOCKER_TLS_CERTDIR= -v "$name:/var/lib/docker" docker:29-dind >/dev/null
      inside sh -c 'mkdir -p /var/lib/docker/appbench/source && ln -s /var/lib/docker/appbench /work && touch /bench-sandbox'
      inside apk add -q --no-cache python3 git curl iproute2 procps postgresql17-client
      # Only what the profile names. Local databases, keys and .env files stay behind.
      files=$(inside python3 -c 'import json,sys; print("\n".join(json.loads(sys.argv[1])["files"]))' "$(cat "$profile")" | tr -d '\r')
      # shellcheck disable=SC2086
      tar -C "$source" --exclude='.env*' --exclude='*.sqlite*' --exclude='.git' --exclude='.impeccable' -cf - $files | docker exec -i "$name" tar -C /work/source -xf -
    fi
    docker start "$name" >/dev/null
    for _ in $(seq 60); do inside docker info >/dev/null 2>&1 && break; sleep 1; done
    docker cp -q "$(native "$PWD/bin")" "$name:/work/"
    for f in bench.py ../native/validate.py; do docker cp -q "$(native "$PWD/$f")" "$name:/work/"; done
    docker cp -q "$(native "$(cd "$(dirname "$profile")" && pwd)/$(basename "$profile")")" "$name:/work/app.json"
    inside chmod -R +x /work/bin
    docker exec -d "$name" sh -c 'exec python3 /work/bench.py /work/run --app /work/app.json --source /work/source "$@" >>/work/run.log 2>&1' sh "$@"
    echo "Running in container $name. Look with: $0 status";;
  status) inside tail -n "${1:-8}" /work/run.log; inside sh -c 'wc -l < /work/run/results.jsonl 2>/dev/null; pgrep -f "[b]ench.py /work" >/dev/null && echo running || echo "not running"';;
  wait) while inside pgrep -f '[b]ench.py /work' >/dev/null; do sleep 5; done; inside tail -n 3 /work/run.log;;
  collect)
    dir=${1:?output directory}; mkdir -p "$dir"
    for f in run/results.jsonl run/facts.json run.log; do docker cp -q "$name:/work/$f" "$(native "$(cd "$dir" && pwd)")/$(basename "$f")"; done;;
  shell) docker exec -it "$name" sh;;
  stop) docker stop "$name";;
  remove) docker rm -f "$name"; docker volume rm "$name";;
  *) echo "unknown command $cmd" >&2; exit 2;;
esac
