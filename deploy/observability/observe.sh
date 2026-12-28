#!/usr/bin/env bash
# Runs Vector (log and metric shipping to OpenObserve) next to the staging stack.
#
#   observe.sh env      create a template deploy/observability/vector.env (0600) to fill in
#   observe.sh up       start the vector container (host network, Docker socket read-only)
#   observe.sh probe    start the uptime/disk/certificate probe container (one JSON line a minute); its probe_id is computed here on the host
#   observe.sh probe-id print the probe_id (12 hex digits) of the named probe for the current PROBE_URL, for a one-shot probe.sh run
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
PROBE_LABEL="io.joos.speedtest.probe"  # ownership marker on every probe container this script starts; its value is the container name
# Host-local secret that keys probe_id (HMAC), created on first use by probe_id.py: mode 0600, never printed, never in the repository, never
# mounted into or passed to a container. Only the 12-digit opaque id reaches the probe. Override with OBSERVE_PROBE_KEY_FILE (absolute, outside the repository).
PROBE_KEY_FILE="${OBSERVE_PROBE_KEY_FILE:-}"

# Refuse before any Docker action: a probe name outside the allowed set, or a Vector name that would clash with a probe.
probe_name() {
  PNAME="${PROBE_CONTAINER-speedtest-probe}"
  # Exact match only: a quoted pattern would let "*" or two names separated by a space through.
  case "$PNAME" in speedtest-probe|speedtest-probe-public|speedtest-probe-internal) return 0 ;; esac
  echo "PROBE_CONTAINER must be one of: $PROBE_NAMES" >&2
  exit 2
}
# compute_probe_id: sets PROBE_ID_VALUE from the config message of probe.sh and the host key, or exits 1 before any Docker action.
# The message (it holds the base path) travels over a pipe only (pipefail keeps a probe.sh failure fatal); the container configuration is exactly the one hashed:
# PROBE_TIMEOUT and PROBE_DATA_DIR of the host are not passed to the container, so they are unset here and the defaults are hashed.
compute_probe_id() {
  if [ -z "$PROBE_KEY_FILE" ]; then
    if [ -n "${XDG_STATE_HOME:-}" ]; then PROBE_KEY_FILE="$XDG_STATE_HOME/speedtest/probe-id.key"
    elif [ -n "${HOME:-}" ]; then PROBE_KEY_FILE="$HOME/.local/state/speedtest/probe-id.key"
    else echo "set OBSERVE_PROBE_KEY_FILE: neither XDG_STATE_HOME nor HOME is set" >&2; exit 1; fi
  fi
  case "$PROBE_KEY_FILE" in /*) ;; *) echo "OBSERVE_PROBE_KEY_FILE (or HOME) must give an absolute probe key path" >&2; exit 1 ;; esac
  command -v python3 >/dev/null 2>&1 || { echo "python3 is required to compute the probe id" >&2; exit 1; }
  PROBE_ID_VALUE=$(env -u PROBE_TIMEOUT -u PROBE_DATA_DIR -u PROBE_ID PROBE_NAME="$PNAME" PROBE_URL="${PROBE_URL:-http://127.0.0.1:18090}" PROBE_INTERVAL=60 \
    sh "$PWD/deploy/observability/probe.sh" -config | python3 -I "$PWD/deploy/observability/probe_id.py" --key-file "$PROBE_KEY_FILE" --repo-root "$PWD") || { echo "cannot compute the probe id" >&2; exit 1; }
  case "$PROBE_ID_VALUE" in ????????????) case "$PROBE_ID_VALUE" in *[!0-9a-f]*) PROBE_ID_VALUE="" ;; esac ;; *) PROBE_ID_VALUE="" ;; esac
  [ -n "$PROBE_ID_VALUE" ] || { echo "cannot compute the probe id" >&2; exit 1; }
}
# require_owned_or_absent: a reserved probe slot may hold a container that is not a probe (a Vector or any other container created by hand).
# It is replaced or removed only when it is demonstrably an owned probe: this script's own entrypoint, command and read-only probe.sh mount (optionally with the image's own /var/lib/speedtest volume, which Docker adds for the Dockerfile VOLUME),
# and either its ownership label for this very name or (the legacy default slot only) no label at all. Only those fields are read; the
# environment (which may hold URL credentials) and raw values are never requested or printed. Anything else refuses before `docker rm`.
require_owned_or_absent() {
  present=$(docker ps -a --filter "name=^${PNAME}\$" --format '{{.Names}}') || { echo "cannot inspect $PNAME: nothing was removed" >&2; exit 1; }
  [ -n "$present" ] || return 0
  ident=$(docker inspect --format '{{index .Config.Labels "'"$PROBE_LABEL"'"}}|{{json .Config.Entrypoint}}|{{json .Config.Cmd}}|{{range .Mounts}}{{.Source}}>{{.Destination}}>{{.RW}}>{{.Type}};{{end}}' "$PNAME" 2>/dev/null) || ident=""
  p_label=${ident%%|*}; p_rest=${ident#*|}; p_ep=${p_rest%%|*}; p_rest=${p_rest#*|}; p_cmd=${p_rest%%|*}; p_mounts=${p_rest#*|}
  owned=0
  if [ "$p_ep" = '["/bin/sh"]' ] && [ "$p_cmd" = '["/probe.sh","-loop"]' ]; then
    # Exactly the read-only probe.sh bind, optionally with the writable data volume Docker adds for the image's VOLUME (either order, nothing else).
    # Entries are split on ';' and each must match exactly: no pattern may swallow a neighbouring mount.
    bind_ok=0; vol_ok=0
    m1=${p_mounts%%;*}; m_rest=${p_mounts#*;}; m2=${m_rest%%;*}; m_rest=${m_rest#*;}
    case "$m1" in
      */deploy/observability/probe.sh'>/probe.sh>false>bind')
        if [ -z "$m_rest" ] && [ -z "$m2" ]; then bind_ok=1
        elif [ -z "$m_rest" ]; then case "$m2" in *'>/var/lib/speedtest>true>volume') vol_ok=1 ;; esac; fi ;;
      *'>/var/lib/speedtest>true>volume')
        if [ -z "$m_rest" ]; then case "$m2" in */deploy/observability/probe.sh'>/probe.sh>false>bind') vol_ok=1 ;; esac; fi ;;
    esac
    if [ "$bind_ok" = 1 ] || [ "$vol_ok" = 1 ]; then
      if [ "$p_label" = "$PNAME" ] || { [ -z "$p_label" ] && [ "$PNAME" = speedtest-probe ]; }; then owned=1; fi
    fi
  fi
  [ "$owned" = 1 ] || { echo "refusing to remove $PNAME: it is not a probe container started by this script (nothing was removed)" >&2; exit 1; }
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
  compute_probe_id
  require_owned_or_absent
  docker rm -f "$PNAME" >/dev/null 2>&1 || true
  # The container runs as before (its own user) and gets no key: only the opaque id.
  docker run -d --name "$PNAME" --restart unless-stopped --network host --label "$PROBE_LABEL=$PNAME" -e PROBE_URL="${PROBE_URL:-http://127.0.0.1:18090}" -e PROBE_INTERVAL=60 \
    -e PROBE_ID="$PROBE_ID_VALUE" \
    -v "$PWD/deploy/observability/probe.sh":/probe.sh:ro --entrypoint /bin/sh "${PROBE_IMAGE:-speedtest-staging:latest}" /probe.sh -loop
  ;;
probe-id) probe_name; compute_probe_id; echo "$PROBE_ID_VALUE" ;;
probe-status) probe_name; docker ps -a --filter "name=^${PNAME}$" --format 'table {{.Names}}\t{{.Status}}'
  # Only known diagnostic fields are printed, one bounded JSON record per line; the validation is in the script below. Raw log lines, and the
  # legacy "target" (which old logs may have filled with a URL carrying credentials), are never shown; malformed lines are only counted.
  docker logs --tail 8 "$PNAME" 2>&1 | python3 -c '
import json, re, sys
# Every field is checked against what probe.sh can emit: integers in a bound, or a closed enum. A value that does not fit is never printed;
# its name is listed in "invalid_fields" and the line is not a valid observed result. null stays an explicit "unavailable" where probe.sh emits it.
KEYS = ("time", "ts", "readyz", "readyz_ms", "outcome", "stage", "curl_family", "dns_ms", "connect_ms", "tls_ms", "first_byte_ms", "total_ms", "cert_days", "cert_status", "disk_free_pct", "probe_id")
TIME = re.compile(r"^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-][0-9]{2}:[0-9]{2})$")
TARGET = re.compile(r"^https?://(\[[0-9a-f:.]{2,45}\]|[a-z0-9._-]{1,253})(:[0-9]{1,5})?$")
PROBE_ID = re.compile(r"^[0-9a-f]{12}$")
MAXLINE = 4096
MAXMS = 600000  # curl -m caps a probe at 5 s; this only bounds nonsense, it does not tighten the producer
ENUMS = {
    "outcome": {"ready", "unready", "http_other", "dns_failure", "dns_timeout", "connect_failed", "connect_timeout", "post_connect_timeout", "tls_failure", "response_timeout", "transfer_timeout", "invalid_target", "unknown"},
    "stage": {"dns", "connect", "post_connect", "tls", "first_byte", "response", "unknown"},
    "curl_family": {"none", "url", "dns", "connect", "tls", "timeout", "transfer", "other"},
    "cert_status": {"not_applicable", "observed", "not_verifiable", "unavailable"},
}
def integer(v, lo, hi):
    return isinstance(v, int) and not isinstance(v, bool) and lo <= v <= hi
def check(k, v):
    if k in ("time", "ts"):
        return isinstance(v, str) and TIME.fullmatch(v) is not None
    if k == "readyz":
        return integer(v, 0, 0) or integer(v, 100, 599)
    if k == "readyz_ms":
        return integer(v, 0, MAXMS)
    if k in ("dns_ms", "connect_ms", "tls_ms", "first_byte_ms", "total_ms"):
        return v is None or integer(v, 0, MAXMS)
    if k == "cert_days":
        return integer(v, -100000, 100000)
    if k == "disk_free_pct":
        return integer(v, -1, 100)
    if k == "probe_id":
        return v is None or isinstance(v, str) and PROBE_ID.fullmatch(v) is not None
    return isinstance(v, str) and v in ENUMS[k]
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
    bad = []
    for k in KEYS:
        if k not in d:
            continue
        if check(k, d[k]):
            out[k] = d[k]
        else:
            bad.append(k)
    if bad:
        out["invalid_fields"] = bad
    print(json.dumps(out))
' ;;
probe-down) probe_name; require_owned_or_absent; docker rm -f "$PNAME" ;;
status) vector_name; docker ps -a --filter "name=^${NAME}$" --format 'table {{.Names}}\t{{.Status}}'; docker logs --tail 8 "$NAME" 2>&1 | cut -c1-200 ;;
down) vector_name; docker rm -f "$NAME" ;;
*) sed -n 2,18p "$0"; exit 1 ;;
esac
