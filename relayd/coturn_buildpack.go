package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Explicit opt-in only: a TURN deployment needs a public address and auth.
type CoturnBuildpack struct{}

func (*CoturnBuildpack) Name() string { return "coturn" }
func (*CoturnBuildpack) Detect(_ string, cfg *RelayConfig) bool {
	return cfg != nil && strings.EqualFold(cfg.Kind, "coturn")
}
func (*CoturnBuildpack) Plan(req DeployRequest, _ string, _ *RelayConfig) (BuildPlan, error) {
	if req.Mode != "turn" {
		return BuildPlan{}, fmt.Errorf("coturn requires protocol turn")
	}
	const image = "debian:bookworm-slim"
	return BuildPlan{Kind: "coturn", RunImage: image, ServicePort: firstNonZero(req.ServicePort, 3478),
		WriteDockerfile: func(dir string) error {
			entry, err := json.Marshal([]string{"/bin/sh", "-ec", coturnStart})
			if err != nil {
				return err
			}
			df := "FROM " + image + "\nRUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends coturn && rm -rf /var/lib/apt/lists/*\nUSER 65532:65532\nENTRYPOINT " + string(entry) + "\n"
			return os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0644)
		}}, nil
}

// Keep credentials out of Docker build layers, process arguments and logs.
const coturnStart = `
: "${TURN_SECRET:?Set TURN_SECRET}" "${TURN_EXTERNAL_IP:?Set TURN_EXTERNAL_IP}" "${TURN_HOST:?Set TURN_HOST}"
case "$TURN_SECRET" in *[!a-zA-Z0-9_+/=-]*) echo "TURN_SECRET must be hex or base64" >&2; exit 1;; esac
[ "${#TURN_SECRET}" -ge 32 ] || { echo "Use a random TURN_SECRET of at least 32 characters" >&2; exit 1; }
case "$TURN_HOST" in *[!a-zA-Z0-9.-]*) echo "Invalid TURN_HOST" >&2; exit 1;; esac
case "$TURN_EXTERNAL_IP" in *[!0-9.]*) echo "Use one external IPv4 address" >&2; exit 1;; esac
umask 077
conf=$(mktemp /tmp/turn.XXXXXX)
printf 'static-auth-secret=%s\n' "$TURN_SECRET" > "$conf"
unset TURN_SECRET
# TURN over TLS (turns:) when a certificate for TURN_HOST is supplied. Accept
# PEM text or base64-encoded PEM. DTLS stays off: browsers do not use it.
tls="--no-tls --no-dtls"
if [ -n "${TURN_TLS_CERT:-}" ] || [ -n "${TURN_TLS_KEY:-}" ]; then
  [ -n "${TURN_TLS_CERT:-}" ] && [ -n "${TURN_TLS_KEY:-}" ] || { echo "Set both TURN_TLS_CERT and TURN_TLS_KEY" >&2; exit 1; }
  pem() { case "$1" in *"-----BEGIN"*) printf '%s\n' "$1" ;; *) printf '%s' "$1" | base64 -d ;; esac; }
  cert=$(mktemp /tmp/turn-cert.XXXXXX)
  key=$(mktemp /tmp/turn-key.XXXXXX)
  pem "$TURN_TLS_CERT" > "$cert" && pem "$TURN_TLS_KEY" > "$key" || { echo "TURN_TLS_CERT and TURN_TLS_KEY must be PEM or base64 PEM" >&2; exit 1; }
  unset TURN_TLS_CERT TURN_TLS_KEY
  tls="--cert=$cert --pkey=$key --tls-listening-port=5349 --no-dtls"
fi
exec turnserver -c "$conf" --use-auth-secret --realm="$TURN_HOST" \
 --listening-ip=0.0.0.0 --external-ip="$TURN_EXTERNAL_IP" --listening-port="$PORT" \
 --min-port="$RELAY_TURN_MIN_PORT" --max-port="$RELAY_TURN_MAX_PORT" \
 --no-cli $tls --no-tcp-relay --no-multicast-peers \
 --denied-peer-ip=0.0.0.0-0.255.255.255 --denied-peer-ip=10.0.0.0-10.255.255.255 \
 --denied-peer-ip=100.64.0.0-100.127.255.255 --denied-peer-ip=127.0.0.0-127.255.255.255 \
 --denied-peer-ip=169.254.0.0-169.254.255.255 --denied-peer-ip=172.16.0.0-172.31.255.255 \
 --denied-peer-ip=192.168.0.0-192.168.255.255 --denied-peer-ip="$TURN_EXTERNAL_IP" \
 --pidfile=/tmp/turn.pid --userdb=/tmp/turn.sqlite --log-file=stdout --simple-log
`
