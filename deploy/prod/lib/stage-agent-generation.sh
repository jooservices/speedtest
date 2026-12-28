stage_agent_generation() (
  stage=''
  fail() { printf 'stage_agent_generation: %s%s\n' "$1" "${stage:+; staged dir kept: $stage}" >&2; exit 1; }
  [ "$#" -eq 3 ] || fail 'usage: stage_agent_generation DEST_PARENT ARCHIVE_PATH PIN_LIST'
  dest_parent=$1 archive=$2 pins=$3
  { [ -d "$dest_parent" ] && [ ! -L "$dest_parent" ]; } || fail "bad DEST_PARENT: $dest_parent"
  { [ -f "$archive" ] && [ -f "$pins" ]; } || fail 'archive or pin list missing/not regular'
  members='SHA256SUMS release.json speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service'
  names=$(tar --no-wildcards -tf "$archive") || fail 'tar listing failed'
  [ "$(printf '%s\n' "$names" | LC_ALL=C sort | tr '\n' ' ')" = "$members " ] \
    || fail 'archive must hold exactly the five members'
  kinds=$(tar -tvf "$archive") || fail 'tar listing failed'
  kinds=$(printf '%s\n' "$kinds" | cut -c1 | LC_ALL=C sort -u)
  [ "$kinds" = '-' ] || fail 'archive holds a non-regular member'
  umask 077
  stage=$(mktemp -d "$dest_parent/.agent-stage.XXXXXXXX") || fail "mktemp failed in $dest_parent"
  for name in release.json SHA256SUMS speedtest-agent-linux-amd64 \
              speedtest-agent-linux-arm64 speedtest-agent.service; do
    out=$stage/$name
    tar_ok=false
    tar --no-wildcards -xOf "$archive" -- "$name" >"$out" && tar_ok=true
    [ "$tar_ok" = true ] || fail "tar extract failed: $name"
    { [ -f "$out" ] && [ ! -L "$out" ]; } || fail "not a regular file: $name"
    expected=$(awk -v n="$name" '$2 == n { print $1; c++ } END { exit c != 1 }' "$pins") \
      || fail "pin missing or duplicated: $name"
    case $expected in
      *[!0-9a-f]*|'') fail "malformed pin: $name" ;;
    esac
    [ "${#expected}" -eq 64 ] || fail "malformed pin length: $name"
    actual=$(sha256sum <"$out") || fail "sha256sum failed: $name"
    actual=${actual%% *}
    digest_ok=false
    [ "$actual" = "$expected" ] && digest_ok=true
    [ "$digest_ok" = true ] || fail "digest mismatch: $name (got $actual)"
  done
  chmod 0755 "$stage/speedtest-agent-linux-amd64" "$stage/speedtest-agent-linux-arm64" || fail 'chmod failed'
  verify_ok=false
  verify_agent_generation "$stage" "$pins" && verify_ok=true
  [ "$verify_ok" = true ] || fail 'verify_agent_generation rejected staged dir'
  printf '%s\n' "$stage"
)
