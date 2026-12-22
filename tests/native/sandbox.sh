#!/usr/bin/env bash
# Run validate.py in a container with its own Docker daemon, network and
# storage, so an installed Relay, its lanes and its images are never touched.
#
#   sandbox.sh check                 results in ./sandbox-results
#   sandbox.sh soak --hours 72       keeps running after you log out
#   sandbox.sh status | report | stop | remove
#
# SANDBOX_CPUS and SANDBOX_MEMORY cap what the test can take from the host.
set -euo pipefail
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
name=${SANDBOX_NAME:-relay-native-test}
cmd=${1:?check, soak, status, report, stop or remove}; shift || true
inside() { docker exec "$name" "$@"; }
collect() {
  mkdir -p sandbox-results
  for f in results.json soak-report.md soak-state.json soak.jsonl relayd.log station.log run.log; do
    docker cp -q "$name:/work/$1/$f" "sandbox-results/$1-$f" 2>/dev/null || true
  done
}
case $cmd in
  check|soak)
    if ! docker container inspect "$name" >/dev/null 2>&1; then
      docker run -d --privileged --name "$name" --restart unless-stopped --cpus "${SANDBOX_CPUS:-2}" --memory "${SANDBOX_MEMORY:-4g}" \
        --memory-swap "${SANDBOX_MEMORY:-4g}" -e DOCKER_TLS_CERTDIR= -v "$name:/var/lib/docker" docker:29-dind >/dev/null
      inside mkdir -p /var/lib/docker/relay-native
      inside ln -s /var/lib/docker/relay-native /work
      inside apk add -q --no-cache python3 git curl iproute2 procps
    fi
    docker start "$name" >/dev/null
    for _ in $(seq 60); do inside docker info >/dev/null 2>&1 && break; sleep 1; done
    docker cp -q bin "$name:/work/"; docker cp -q validate.py "$name:/work/"
    inside chmod -R +x /work/bin
    if [[ $cmd == soak ]]; then
      docker exec -d "$name" sh -c 'exec python3 /work/validate.py soak /work/soak --disposable --bin /work/bin "$@" >> /work/soak-run.log 2>&1' sh "$@"
      echo "Running in container $name. Look with: $0 status"
    else
      run=check-$(date +%s)
      rc=0; inside python3 /work/validate.py check "/work/$run" --disposable --bin /work/bin "$@" || rc=$?
      collect "$run"; exit $rc
    fi;;
  status) inside tail -n 5 /work/soak-run.log; inside pgrep -f 'validate.py soak' >/dev/null && echo running || echo "not running";;
  report) inside python3 /work/validate.py report /work/soak || true; collect soak; cat sandbox-results/soak-soak-report.md;;
  stop) docker stop "$name";;
  remove) docker rm -f "$name"; docker volume rm "$name";;
  *) echo "unknown command $cmd" >&2; exit 2;;
esac
