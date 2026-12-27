#!/usr/bin/env bash
# Runs Vector (log and metric shipping to OpenObserve) next to the staging stack.
#
#   observe.sh env      create a template deploy/observability/vector.env (0600) to fill in
#   observe.sh up       start the vector container (host network, Docker socket read-only)
#   observe.sh probe    start the uptime/disk/certificate probe container (one JSON line a minute)
#   observe.sh probe-status | probe-down   state / removal of one probe container only
#   observe.sh status   Vector container state and its last lines
#   observe.sh down     stop and remove the Vector container
#
# Public and internal probes run side by side: PROBE_CONTAINER (default speedtest-probe, unchanged) must be one of
# speedtest-probe, speedtest-probe-public, speedtest-probe-internal, and each command touches only that container:
#   PROBE_CONTAINER=speedtest-probe-public   PROBE_URL=https://speedtest.example.test observe.sh probe
#   PROBE_CONTAINER=speedtest-probe-internal PROBE_URL=http://127.0.0.1:18090         observe.sh probe
#   PROBE_CONTAINER=speedtest-probe-public observe.sh probe-status      (and probe-down)
# Any other PROBE_CONTAINER value is refused before Docker is called. OBSERVE_CONTAINER may not name a probe container.
# Needs Docker access (sg docker -c "deploy/observability/observe.sh up"). The credentials are never printed by this script.
set -euo pipefail
cd "$(dirname "$0")/../.."
ENV_FILE="${OBSERVE_ENV_FILE:-deploy/observability/vector.env}"
NAME="${OBSERVE_CONTAINER:-speedtest-vector}"
IMAGE="${VECTOR_IMAGE:-timberio/vector:0.43.1-alpine}"
PROBE_NAMES="speedtest-probe speedtest-probe-public speedtest-probe-internal"

# Refuse before any Docker action: a probe name outside the allowed set, or a Vector name that would clash with a probe.
probe_name() {
  PNAME="${PROBE_CONTAINER-speedtest-probe}"
  # Exact match only: a quoted pattern would let "*" or two names separated by a space through.
  case "$PNAME" in speedtest-probe|speedtest-probe-public|speedtest-probe-internal) return 0 ;; esac
  echo "PROBE_CONTAINER must be one of: $PROBE_NAMES" >&2
  exit 2
}
vector_name() {
  case "$NAME" in speedtest-probe|speedtest-probe-public|speedtest-probe-internal) echo "OBSERVE_CONTAINER must not be a probe container name" >&2; exit 2 ;; esac
  case "$NAME" in *[!a-zA-Z0-9_.-]*|"") echo "OBSERVE_CONTAINER has unsupported characters" >&2; exit 2 ;; esac
}

case "${1:-status}" in
env)
  [ -f "$ENV_FILE" ] && { echo "$ENV_FILE exists"; exit 0; }
  umask 077
  printf '# OpenObserve ingestion settings for Vector. Use a dedicated ingest user (not the root user) in production.\nOPENOBSERVE_URL=http://127.0.0.1:15080\nOPENOBSERVE_ORG=default\nOPENOBSERVE_USER=\nOPENOBSERVE_PASSWORD=\n' > "$ENV_FILE"
  echo "wrote a template $ENV_FILE (mode 0600): fill in OPENOBSERVE_USER and OPENOBSERVE_PASSWORD"
  ;;
up)
  vector_name
  [ -f "$ENV_FILE" ] || { echo "missing $ENV_FILE: run observe.sh env"; exit 1; }
  # The error branch must run when either grep fails, so the A && B || C chain is intended.
  # shellcheck disable=SC2015
  grep -q '^OPENOBSERVE_USER=.' "$ENV_FILE" && grep -q '^OPENOBSERVE_PASSWORD=.' "$ENV_FILE" || { echo "fill in OPENOBSERVE_USER and OPENOBSERVE_PASSWORD in $ENV_FILE"; exit 1; }
  [ "$(stat -c %a "$ENV_FILE")" = 600 ] || { echo "$ENV_FILE must be mode 0600"; exit 1; }
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  docker volume create speedtest-vector-data >/dev/null
  docker run -d --name "$NAME" --restart unless-stopped --network host --env-file "$ENV_FILE" \
    -v "$PWD/deploy/observability/vector.yaml":/etc/vector/vector.yaml:ro -v speedtest-vector-data:/var/lib/vector \
    -v /var/run/docker.sock:/var/run/docker.sock:ro "$IMAGE" --config /etc/vector/vector.yaml
  ;;
probe)
  probe_name
  docker rm -f "$PNAME" >/dev/null 2>&1 || true
  docker run -d --name "$PNAME" --restart unless-stopped --network host -e PROBE_URL="${PROBE_URL:-http://127.0.0.1:18090}" -e PROBE_INTERVAL=60     -v "$PWD/deploy/observability/probe.sh":/probe.sh:ro --entrypoint /bin/sh "${PROBE_IMAGE:-speedtest-staging:latest}" /probe.sh -loop
  ;;
probe-status) probe_name; docker ps -a --filter "name=^${PNAME}$" --format 'table {{.Names}}\t{{.Status}}'
  # Only known diagnostic fields are printed, one bounded JSON record per line. Raw log lines, and the legacy "target"
  # (which old logs may have filled with a URL carrying credentials), are never shown; malformed lines are only counted.
  docker logs --tail 8 "$PNAME" 2>&1 | python3 -c '
import json, re, sys
KEYS = ("ts", "time", "readyz", "readyz_ms", "outcome", "stage", "curl_family", "dns_ms", "connect_ms", "tls_ms", "first_byte_ms", "total_ms", "cert_days", "cert_status", "disk_free_pct")
SAFE = re.compile(r"^[A-Za-z0-9_.:+-]{0,40}$")
TARGET = re.compile(r"^https?://(\[[0-9a-f:.]{2,45}\]|[a-z0-9._-]{1,253})(:[0-9]{1,5})?$")
MAXLINE = 4096
MAXINT = 10**13
for line in sys.stdin:
    # Oversized lines are dropped before JSON parsing; deeply nested ones raise RecursionError, not ValueError.
    try:
        if len(line) > MAXLINE:
            raise ValueError
        d = json.loads(line)
        if not isinstance(d, dict) or d.get("msg") != "probe":
            raise ValueError
    except (ValueError, RecursionError):
        print(json.dumps({"unparsed": "line ignored"}))
        continue
    out = {}
    t = d.get("target")
    if isinstance(t, str) and (t == "invalid" or TARGET.fullmatch(t)):
        out["target"] = t
    elif "target" in d:
        out["target"] = "hidden"
    for k in KEYS:
        v = d.get(k)
        # The probe emits integers or null: floats (NaN, Infinity), bools and huge integers are not printed.
        if v is None or isinstance(v, int) and not isinstance(v, bool) and abs(v) <= MAXINT or isinstance(v, str) and SAFE.fullmatch(v):
            if k in d:
                out[k] = v
    print(json.dumps(out))
' ;;
probe-down) probe_name; docker rm -f "$PNAME" ;;
status) vector_name; docker ps -a --filter "name=^${NAME}$" --format 'table {{.Names}}\t{{.Status}}'; docker logs --tail 8 "$NAME" 2>&1 | cut -c1-200 ;;
down) vector_name; docker rm -f "$NAME" ;;
*) sed -n 2,19p "$0"; exit 1 ;;
esac
