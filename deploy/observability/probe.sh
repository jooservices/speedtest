#!/usr/bin/env sh
# Uptime and host probe: one JSON line per run on stdout, for Vector/journald to ship and for alert rules to read.
#
#   probe.sh                       one run
#   PROBE_INTERVAL=60 probe.sh -loop   keep running every PROBE_INTERVAL seconds (container use)
#
# Settings (invalid values fall back to the default):
#   PROBE_URL        base URL, http:// or https:// (default http://127.0.0.1:18090). The request uses scheme, host, optional numeric
#                    port (bracketed IPv6 literals such as http://[::1]:18090 included) and the base path; /readyz is always appended.
#                    Userinfo, query and fragment are never sent and never logged. A malformed authority or path gives
#                    invalid_target and no request (nothing is stripped and then sent as a different target); so does an empty, over-long (label > 63, host > 253) or otherwise unsupported host label (never truncated or edited),
#                    so does a port outside 1-65535,
#                    and so does curl exit 3 (URL malformed) for a target that passed the checks above.
#   PROBE_DATA_DIR   disk to watch (default /)
#   PROBE_TIMEOUT    whole-request timeout in positive seconds, fractions allowed (e.g. 0.5), up to 5 (default 5, larger or invalid values give 5)
#   PROBE_INTERVAL   seconds between runs in -loop mode (default 60)
#   PROBE_NAME       name of this probe in the identity (default probe; observe.sh passes the container name); [A-Za-z0-9._-], 1-64 chars (-config only)
#   PROBE_ID         12 lower-case hex digits, REQUIRED outside -config (see probe_id below)
#
# Existing fields (meaning unchanged):
#   target          scheme://host[:port] of the probe, (host ASCII-lowercased, otherwise exactly as requested: a-z 0-9 . _ -,
#                   labels 1-63 chars, host <= 253 chars; port in canonical decimal, so :00080 logs as :80), "invalid" when PROBE_URL is unusable. Never contains credentials, path or query.
#   readyz          numeric HTTP status of /readyz, 0 = no HTTP reply
#   readyz_ms       total request time in ms (same value as total_ms, 0 when unavailable)
#   cert_days       days until the leaf TLS certificate of an https PROBE_URL expires, read from the same single curl request
#                   (write-out %{certs}, first Expire date only); -1 when not https, absent, invalid or unsupported by curl
#   disk_free_pct   free space of PROBE_DATA_DIR in percent, -1 when unreadable
# New fields (bounded enums, no free text):
#   cert_status  not_applicable | observed | not_verifiable | unavailable   (what cert_days means; cert_days and readyz keep their meaning)
#             observed = leaf expiry read from the same single request (cert_days is real and may be <= 0 for an expired certificate);
#             not_verifiable = https trust validation failed (curl exit 51, 60, 83, 90 or 91): verification stays strict, no certificate is read, cert_days = -1;
#             unavailable = a TLS response was obtained (HTTP status received or curl exit 0) but no usable expiry was reported, cert_days = -1;
#             not_applicable = http, invalid target, or no completed TLS session (cert_days = -1).
#   outcome   ready (200) | unready (503) | http_other | dns_failure | dns_timeout | connect_failed |
#             connect_timeout | post_connect_timeout | tls_failure | response_timeout | transfer_timeout | invalid_target | unknown
#             connect_failed = curl exit 7 (any connect error, a refused connection included): curl's stable fields (exit code,
#             timings, num_connects) do not tell a refusal from an unreachable network or a reset, and the error text is not
#             portable (it is never used), so no finer outcome is claimed.
#             post_connect_timeout = curl timed out after the transport was established (curl num_connects >= 1) while neither a TLS
#             nor a first-byte phase is evidenced; connect_timeout is only reported when no connection is known to exist.
#             transfer_timeout = an HTTP status was received (readyz keeps it) and the -m limit expired afterwards.
#   stage     dns | connect | post_connect | tls | first_byte | response | unknown   (phase reached or failed in; response = HTTP status received;
#             post_connect = transport established, later phase not provable)
#   curl_family  none | url | dns | connect | tls | timeout | transfer | other   (family of the curl exit code)
#   dns_ms, connect_ms, tls_ms, first_byte_ms, total_ms
#             CUMULATIVE milliseconds since the request started (curl time_namelookup, time_connect, time_appconnect,
#             time_starttransfer, time_total, truncated to whole ms), NOT per-phase durations: a phase's own duration is the
#             difference to the previous one. null = the phase did not complete or does not apply: tls_ms is always null
#             for http, dns_ms is null for an IPv4 literal, and all five are null when curl's write-out is malformed.
#   probe_id  the PROBE_ID given to this process: exactly 12 lower-case hex digits, computed on the trusted host by observe.sh (deploy/observability/
#             probe_id.py: the first 48 bits of HMAC-SHA256 under a host-local key over the config message of `probe.sh -config`). probe.sh holds no key
#             and computes nothing; it only validates the shape. A missing or malformed PROBE_ID is refused (exit 2, no record, message on stderr):
#             an unidentified record would join the shared `legacy` partition and conflate two probes. Deterministic per named probe and configuration.
#   -config   prints the canonical normalized configuration (name, scheme, host, port, base path, timeout, interval, data dir; no userinfo/query/
#             fragment) and exits. It contains the base path: only ever pipe it to the identity helper, never to a log.
# An outcome other than ready/unready/http_other only describes what this probe observed; it does not say the center is down.
set -u
LC_ALL=C
export LC_ALL

URL="${PROBE_URL:-http://127.0.0.1:18090}"
DIR="${PROBE_DATA_DIR:-/}"
TIMEOUT="${PROBE_TIMEOUT:-5}"
INTERVAL="${PROBE_INTERVAL:-60}"
FMT='%{http_code}|%{time_namelookup}|%{time_connect}|%{time_appconnect}|%{time_starttransfer}|%{time_total}|%{num_connects}'

# dec VALUE: strip leading zeros into $N ("0" stays "0") so shell arithmetic never reads octal.
dec() { N=$1; while :; do case "$N" in 0?*) N=${N#0};; *) break;; esac; done; }

case "$TIMEOUT" in ""|*[!0-9.]*|*.*.*|?????????*) TIMEOUT=5;; esac
t_ip=${TIMEOUT%%.*}; t_fr=""
case "$TIMEOUT" in *.*) t_fr=${TIMEOUT#*.};; esac
[ -n "$t_ip" ] || t_ip=0
t_fr="${t_fr}000"; t_fr=${t_fr%"${t_fr#???}"}
dec "$t_ip"; t_ip=$N
dec "$t_fr"; t_fr=$N
T_MS=$(( t_ip * 1000 + t_fr ))
if [ "$T_MS" -lt 1 ] || [ "$T_MS" -gt 5000 ]; then T_MS=5000; fi
if [ $(( T_MS % 1000 )) -eq 0 ]; then TIMEOUT=$(( T_MS / 1000 ))
else TIMEOUT=$(( T_MS / 1000 )).$(printf '%03d' $(( T_MS % 1000 ))); fi
case "$INTERVAL" in ""|*[!0-9]*|???????*) INTERVAL=60;; esac
dec "$INTERVAL"; INTERVAL=$N
if [ "$INTERVAL" -lt 1 ]; then INTERVAL=60; fi

# finish_target: completes TARGET (log label, never path) and BASE (what curl gets: scheme, host, port, base path; never userinfo/query/fragment).
finish_target() {
  BASE="$SCHEME://$HOSTRAW"
  if [ -n "$PORT" ]; then TARGET="$TARGET:$PORT"; BASE="$BASE:$PORT"; fi
  BASE="$BASE$bpath"
  VALID=1
}

# parse_target: sets VALID, TARGET (safe to emit), BASE, SCHEME, HOSTRAW, PORT, ISIP. Malformed authority/path => invalid, never sanitized and sent.
parse_target() {
  VALID=0; TARGET=invalid; SCHEME=""; HOSTRAW=""; PORT=""; BASE=""; ISIP=0; bpath=""
  case "$URL" in
    http://*) SCHEME=http; rest=${URL#http://};;
    https://*) SCHEME=https; rest=${URL#https://};;
    *) return 0;;
  esac
  auth=${rest%%[/?#]*}
  tail=${rest#"$auth"}
  # Conservative fail-closed: userinfo may only precede the first '/', '?' or '#'. An '@' anywhere after that split
  # (path, query, fragment) is ambiguous with a malformed userinfo such as user:12/x@host, so the URL is rejected, never retargeted.
  case "$tail" in *@*) return 0;; esac
  bpath=""
  case "$tail" in /*) bpath=${tail%%[?#]*};; esac
  while :; do case "$bpath" in */) bpath=${bpath%/};; *) break;; esac; done
  case "$bpath" in *[!A-Za-z0-9._~%/+=,:-]*) return 0;; esac
  # Every '%' of the base path must start a valid escape (two hex digits), as for userinfo below; a malformed one is invalid, never sent.
  case "$bpath" in *%|*%?|*%[!0-9A-Fa-f]*|*%?[!0-9A-Fa-f]*) return 0;; esac
  # Userinfo is validated before it is stripped: at most one '@', non-empty, and only RFC 3986 userinfo characters
  # (no whitespace, quotes, brackets or a second '@'), every '%' followed by two hex digits. Anything else is invalid, never retargeted.
  case "$auth" in
    *@*)
      ui=${auth%%@*}
      case "${auth#*@}" in *@*) return 0;; esac
      case "$ui" in ""|:*) return 0;; esac
      case "$ui" in *[!A-Za-z0-9._~%!\$\&\'\(\)\*+,\;=:-]*) return 0;; esac
      case "$ui" in *%|*%?|*%[!0-9A-Fa-f]*|*%?[!0-9A-Fa-f]*) return 0;; esac
      auth=${auth#*@};;
  esac
  V6=0; lit=""
  case "$auth" in
    \[*\]) V6=1; lit=${auth#\[}; lit=${lit%\]};;
    \[*\]:*) V6=1; lit=${auth#\[}; lit=${lit%%\]:*}; PORT=${auth#*\]:};;
    \[*) return 0;;
    *) HOSTRAW=${auth%%:*}; case "$auth" in *:*) PORT=${auth#*:};; esac;;
  esac
  case "$PORT" in *[!0-9]*|??????*) return 0;; esac
  if [ -n "$PORT" ]; then
    dec "$PORT"
    [ "$N" -ge 1 ] && [ "$N" -le 65535 ] || return 0
    PORT=$N  # canonical decimal: :00080 and :80 are one target and one request destination
  fi
  if [ "$V6" = 1 ]; then
    case "$lit" in ""|*[!0-9A-Fa-f:.]*|*:::*) return 0;; esac
    [ "${#lit}" -le 45 ] || return 0
    colons=$(printf '%s' "$lit" | tr -cd ':')
    [ "${#colons}" -ge 2 ] || return 0
    HOSTRAW="[$lit]"; ISIP=1
    TARGET="$SCHEME://[$(printf '%s' "$lit" | tr 'A-F' 'a-f')]"
    finish_target
    return 0
  fi
  [ -n "$HOSTRAW" ] || return 0
  case "$HOSTRAW" in *[!A-Za-z0-9._-]*) return 0;; esac
  # Exact hostname characters, ASCII lower-cased: nothing is deleted or truncated, so two different requests never share a label.
  # An empty label (leading, trailing or double dot), a label > 63 chars or a host > 253 chars is invalid_target with no request.
  host=$(printf '%s' "$HOSTRAW" | tr 'ABCDEFGHIJKLMNOPQRSTUVWXYZ' 'abcdefghijklmnopqrstuvwxyz')
  [ "${#host}" -le 253 ] || return 0
  case "$host" in .*|*.|*..*) return 0;; esac
  badlabel=0
  oldifs=$IFS; IFS=.; set -f
  for l in $host; do [ "${#l}" -le 63 ] || badlabel=1; done
  set +f; IFS=$oldifs
  [ "$badlabel" = 0 ] || return 0
  case "$host" in *[!0-9.]*) ;; *) ISIP=1;; esac
  TARGET="$SCHEME://$host"
  finish_target
}

# to_ms SECONDS: curl seconds ("0.001234") -> whole ms in $MS; "null" when zero (phase absent) or malformed.
# $PHOK is 1 when the value was a well-formed number (zero included).
to_ms() {
  MS=null; PHOK=0
  case "$1" in ""|*[!0-9.]*|.*|*.|*.*.*|?????????????*) return 0;; esac
  PHOK=1
  case "$1" in *[1-9]*) ;; *) return 0;; esac
  ip=${1%%.*}; fr=""
  case "$1" in *.*) fr=${1#*.};; esac
  fr="${fr}000"; fr=${fr%"${fr#???}"}
  dec "$ip"; ip=$N
  dec "$fr"; fr=$N
  MS=$(( ip * 1000 + fr ))
}

# phase_stage: phase in progress when the request ended, from the cumulative timings only.
phase_stage() {
  if [ "$PHASES" != 1 ]; then PSTAGE=unknown
  elif [ "$ISIP" != 1 ] && [ "$DNS" = null ]; then PSTAGE=dns
  elif [ "$CONN" = null ]; then PSTAGE=connect
  elif [ "$SCHEME" = https ] && [ "$TLS" = null ]; then PSTAGE=tls
  elif [ "$FIRST" = null ]; then PSTAGE=first_byte
  else PSTAGE=response
  fi
}

# classify: uses rc and the c_* fields from curl's write-out; sets code, DNS..TOTAL, PHASES, OUTCOME, STAGE, FAMILY.
classify() {
  case "$rc" in
    0) FAMILY=none;;
    3) FAMILY=url;;
    6) FAMILY=dns;;
    7) FAMILY=connect;;
    28) FAMILY=timeout;;
    35|51|53|54|58|59|60|64|66|77|80|82|83|90|91|98) FAMILY=tls;;
    18|52|55|56) FAMILY=transfer;;
    *) FAMILY=other;;
  esac
  case "$c_code" in
    [1-5][0-9][0-9]) code=$c_code;;
    *) code=0;;
  esac
  to_ms "$c_dns"; DNS=$MS; ok=$PHOK
  to_ms "$c_conn"; CONN=$MS; ok=$((ok + PHOK))
  to_ms "$c_app"; TLS=$MS; ok=$((ok + PHOK))
  to_ms "$c_first"; FIRST=$MS; ok=$((ok + PHOK))
  to_ms "$c_total"; TOTAL=$MS; ok=$((ok + PHOK))
  if [ "$ok" -eq 5 ]; then
    PHASES=1
    if [ "$SCHEME" = http ]; then TLS=null; fi
    if [ "$ISIP" = 1 ]; then DNS=null; fi
  else
    DNS=null; CONN=null; TLS=null; FIRST=null; TOTAL=null
  fi
  if [ "$code" -ne 0 ]; then
    STAGE=response
    case "$code" in 200) OUTCOME=ready;; 503) OUTCOME=unready;; *) OUTCOME=http_other;; esac
    # Status is kept as received; only a curl timeout (28) after the status line is surfaced as a distinct outcome.
    if [ "$rc" -eq 28 ]; then OUTCOME=transfer_timeout; fi
    return 0
  fi
  phase_stage
  case "$FAMILY" in
    dns) OUTCOME=dns_failure; STAGE=dns;;
    connect) OUTCOME=connect_failed; STAGE=connect;;
    tls) OUTCOME=tls_failure; STAGE=tls;;
    timeout)
      STAGE=$PSTAGE
      case "$PSTAGE" in
        dns) OUTCOME=dns_timeout;;
        connect)
          # time_connect can stay 0 on a stalled TLS handshake although the TCP connection exists (num_connects >= 1).
          if [ "$NC" -ge 1 ]; then OUTCOME=post_connect_timeout; STAGE=post_connect
          else OUTCOME=connect_timeout; fi;;
        tls) OUTCOME=tls_failure;;
        first_byte) OUTCOME=response_timeout;;
      esac;;
    url) OUTCOME=invalid_target; STAGE=unknown;;
    none) STAGE=unknown;;
    *) STAGE=$PSTAGE;;
  esac
  # No HTTP status was received on this path (code is 0), so the response stage is never claimed:
  # a complete timing set only proves the first byte phase.
  if [ "$STAGE" = response ]; then STAGE=first_byte; fi
}

# cert_check: sets CERT from the first (leaf) "Expire date:" line of curl's %{certs} write-out of the same https request.
# No second handshake, no helper process. Absent, malformed or unsupported => -1. Nothing from curl's output is logged.
cert_check() {
  CERT=-1; CSTAT=not_applicable
  [ "$SCHEME" = https ] || return 0
  # Strict verification stays on: after a validation failure nothing is read and cert_days stays -1.
  case "$rc" in
    51|60|83|90|91) CSTAT=not_verifiable; return 0;;
  esac
  if cert_parse; then
    CSTAT=observed
  else
    CERT=-1
    # An HTTP status (or curl exit 0) proves the TLS session completed; the expiry just was not reported.
    if [ "$rc" -eq 0 ] || [ "$code" -ne 0 ]; then CSTAT=unavailable; fi
  fi
  return 0
}

# cert_parse: returns 0 and sets CERT only for a well-formed leaf expiry in $out; returns 1 otherwise. No logging of curl output.
cert_parse() {
  expiry=$(printf '%s\n' "$out" | tr -d '\r' | awk '/^Expire date:/ { sub(/^Expire date:[ \t]*/, ""); print; exit }')
  [ -n "$expiry" ] || return 1
  [ "${#expiry}" -le 40 ] || return 1
  case "$expiry" in *[!A-Za-z0-9:" "]*) return 1;; esac
  case "$expiry" in *" GMT") ;; *) return 1;; esac
  exp=$(date -d "$expiry" +%s 2>/dev/null || echo 0)
  case "$exp" in ""|*[!0-9]*) exp=0;; esac
  [ "$exp" -gt 0 ] || return 1
  CERT=$(( (exp - $(date +%s)) / 86400 ))
}

probe_once() {
  DNS=null; CONN=null; TLS=null; FIRST=null; TOTAL=null; PHASES=0; NC=-1
  code=0; OUTCOME=unknown; STAGE=unknown; FAMILY=other; CSTAT=not_applicable
  if [ "$VALID" = 1 ]; then
    fmt=$FMT
    if [ "$SCHEME" = https ]; then fmt="$FMT"'\n%{certs}'; fi
    out=$(curl -s -g -o /dev/null -m "$TIMEOUT" -w "$fmt" "$BASE/readyz" 2>/dev/null)
    rc=$?
    c_code=""; c_dns=""; c_conn=""; c_app=""; c_first=""; c_total=""
    IFS= read -r wline <<EOF
$out
EOF
    # Last write-out field is num_connects: accepted only as 1-3 digits; anything else leaves NC=-1 (unknown) and the line untouched.
    case "$wline" in
      *'|'*)
        nc_raw=${wline##*|}
        case "$nc_raw" in
          ""|*[!0-9]*|????*) ;;
          *) dec "$nc_raw"; NC=$N; wline=${wline%|*};;
        esac;;
    esac
    IFS='|' read -r c_code c_dns c_conn c_app c_first c_total _ <<EOF
$wline
EOF
    classify
    cert_check
  else
    OUTCOME=invalid_target; FAMILY=none; CERT=-1
  fi
  ms=0
  if [ "$TOTAL" != null ]; then ms=$TOTAL; fi
  free=$(df -P "$DIR" 2>/dev/null | awk 'NR==2 { gsub("%","",$5); print 100-$5 }')
  case "$free" in ""|*[!0-9]*) free=-1;; esac
  printf '{"time":"%s","level":"INFO","msg":"probe","component":"probe","target":"%s","readyz":%s,"readyz_ms":%s,"cert_days":%s,"cert_status":"%s","disk_free_pct":%s,"outcome":"%s","stage":"%s","curl_family":"%s","dns_ms":%s,"connect_ms":%s,"tls_ms":%s,"first_byte_ms":%s,"total_ms":%s,"probe_id":%s}\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$TARGET" "$code" "$ms" "$CERT" "$CSTAT" "$free" \
    "$OUTCOME" "$STAGE" "$FAMILY" "$DNS" "$CONN" "$TLS" "$FIRST" "$TOTAL" "$PROBE_ID"
}

# field VALUE: appends one length-prefixed field to MSG, so no two different configurations share a message.
field() { MSG="$MSG${#1}:$1
"; }

# config_message: prints the canonical, normalized active configuration of this named probe (-config mode). It contains the base path, so it is
# only ever written to a pipe that the host identity helper reads (deploy/observability/probe_id.py), never to a log. Nothing is hashed here.
config_message() {
  name="${PROBE_NAME:-probe}"
  case "$name" in ""|*[!A-Za-z0-9._-]*|?????????????????????????????????????????????????????????????????*) echo "probe.sh: PROBE_NAME must be 1-64 characters of A-Za-z0-9._-" >&2; return 2;; esac
  MSG=""; field speedtest-probe-id-v1; field "$name"
  if [ "$VALID" = 1 ]; then field "$TARGET"; field "$bpath"; else field invalid; field ""; fi
  field "$T_MS"; field "$INTERVAL"; field "$DIR"
  printf '%s' "$MSG"
}

# require_probe_id: PROBE_ID must be exactly 12 lower-case hex digits (computed on the trusted host, never here); sets PROBE_ID to its JSON string.
# Anything else is refused: a record without an identity would fall into the shared legacy partition and conflate two probes again.
require_probe_id() {
  case "${PROBE_ID:-}" in
    ????????????) case "$PROBE_ID" in *[!0-9a-f]*) ;; *) PROBE_ID="\"$PROBE_ID\""; return 0;; esac;;
  esac
  echo "probe.sh: PROBE_ID must be 12 lower-case hex digits (observe.sh probe-id computes it); no record written" >&2
  return 2
}

parse_target
if [ "${1:-}" = "-config" ]; then config_message; exit $?; fi
require_probe_id || exit 2
if [ "${1:-}" = "-loop" ]; then
  while :; do probe_once; sleep "$INTERVAL"; done
else
  probe_once
fi
