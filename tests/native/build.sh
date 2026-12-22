#!/usr/bin/env bash
# Build relayd, Station and the test helper for Linux into tests/native/bin.
set -euo pipefail
cd "$(dirname "$0")"
out=$PWD/bin; mkdir -p "$out"
export GOOS=linux GOARCH=${GOARCH:-$(go env GOHOSTARCH)} CGO_ENABLED=0
(cd app && go build -trimpath -ldflags="-s -w" -o "$out/app" .)
(cd ../../station && go build -mod=mod -trimpath -o "$out/station" .)
(cd ../../relayd && go build -trimpath -o "$out/relayd" .)
