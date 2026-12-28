verify_agent_generation() (
  die() { printf 'verify_agent_generation: %s\n' "$1" >&2; exit 1; }
  [ "$#" -eq 2 ] || die 'usage: verify_agent_generation DIRECTORY EXPECTED_FILE_DIGESTS'
  d=$1; p=$2
  { [ -d "$d" ] && [ ! -L "$d" ]; } || die "not a real directory: $d"
  { [ -f "$p" ] && [ ! -L "$p" ]; } || die "pin list not a regular file: $p"
  A='speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service'
  PINSET="SHA256SUMS release.json $A"
  SUMSET="$A speedtest-center-linux-amd64 speedtest-migrate-linux-amd64"
  inset() { for x in $2; do [ "$x" = "$1" ] && return 0; done; return 1; } # exact match
  dg() { t=${1#*" $2:"}; printf '%s' "${t%% *}"; }
  load() { # $1 = file, $2 = exact name set; one "<64 hex>  name" per line -> r=" name:hex ..."
    r=' '
    while IFS= read -r l || [ -n "$l" ]; do
      g=${l%% *}; n=${l#"$g"}
      case $n in '  '*|' *'*) n=${n#??} ;; *) die "malformed line in $1" ;; esac
      case $g in *[!0-9a-f]*) die "bad digest in $1" ;; esac; [ "${#g}" -eq 64 ] || die "bad digest in $1"
      inset "$n" "$2" || die "unexpected entry in $1: $n"
      case $r in *" $n:"*) die "duplicate entry in $1: $n" ;; esac
      r="$r$n:$g "
    done < "$1"
    for n in $2; do case $r in *" $n:"*) ;; *) die "missing entry in $1: $n" ;; esac; done
  }
  c=0
  for e in "$d"/* "$d"/.[!.]* "$d"/..?*; do
    [ -e "$e" ] || [ -L "$e" ] || continue
    { [ ! -L "$e" ] && [ -f "$e" ]; } || die "not a regular file: $e"
    inset "${e##*/}" "$PINSET" || die "unexpected file: ${e##*/}"; c=$((c + 1))
  done
  [ "$c" -eq 5 ] || die "directory must hold exactly 5 files, has $c"
  load "$p" "$PINSET"; P=$r
  for n in $PINSET; do
    h=$(sha256sum < "$d/$n") || die "cannot hash: $n"
    [ "${h%% *}" = "$(dg "$P" "$n")" ] || die "digest mismatch vs pin list: $n"
  done
  load "$d/SHA256SUMS" "$SUMSET"; S=$r # image-only entries parsed only, never opened
  for n in $A; do [ "$(dg "$S" "$n")" = "$(dg "$P" "$n")" ] || die "SHA256SUMS digest mismatch: $n"; done
  # release.json is pinned by bytes above; now require that it is the exact manifest of this SHA256SUMS.
  python3 -I -c '
import datetime, json, re, sys
def die(m): sys.exit("release.json: " + m)
def members(pairs):
    d = {}
    for k, v in pairs:
        if k in d: die("duplicate key " + k)
        d[k] = v
    return d
def const(c): die("non-JSON constant " + c)
try:
    with open(sys.argv[1], "rb") as fh:
        m = json.loads(fh.read().decode("utf-8"), object_pairs_hook=members, parse_constant=const)
except (OSError, ValueError, RecursionError):
    die("unreadable or malformed JSON")
if not isinstance(m, dict) or set(m) != {"version", "commit", "builtAt", "files"}: die("unexpected top-level members")
v, c, t, f = m["version"], m["commit"], m["builtAt"], m["files"]
SV = r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?(\+([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?"
if not (isinstance(v, str) and len(v) <= 64 and re.fullmatch(SV, v)): die("invalid version")
pre = v.split("+", 1)[0].partition("-")[2]
if any(len(p) > 1 and p[0] == "0" and p.isdigit() for p in pre.split(".") if pre): die("invalid version")
if not (isinstance(c, str) and c): die("empty commit")
try:
    ok = (isinstance(t, str) and re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z", t)
          and datetime.datetime.strptime(t, "%Y-%m-%dT%H:%M:%SZ") != datetime.datetime(1, 1, 1))
except ValueError:
    ok = False
if not ok: die("invalid builtAt")
if not isinstance(f, dict): die("files is not an object")
e = dict(x.split(":") for x in sys.argv[2].split())
if f != e: die("file inventory or digest differs from SHA256SUMS")
' "$d/release.json" "$S" || die 'release.json is not the exact manifest of SHA256SUMS'
)
