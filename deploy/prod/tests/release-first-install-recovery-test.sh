#!/usr/bin/env bash
# Fixture-only first-install recovery. Docker is replaced by an in-process stub.
set -euo pipefail
w=$(mktemp -d)
trap 'rm -rf -- "$w"' EXIT
export SPEEDTEST_ROOT="$w"
# shellcheck source=/dev/null
source "$(dirname -- "${BASH_SOURCE[0]}")/../lib/release-activate.sh"
mkdir -p "$SPEEDTEST_ROOT/state"
txn="$SPEEDTEST_ROOT/state/txn"
ctr="$SPEEDTEST_ROOT/fake-container"
pairs="$SPEEDTEST_ROOT/state/pairs"
sha=$(printf '%064d' 1)
new_journal() {
  printf 'phase switching\nfrom none\nto sha256:%s %s\ncid %s\n' "$sha" "$sha" "$sha" > "$txn"
}
docker() {
  case "$*" in
    'rm -f speedtest-center')
      if [ "${MOCK_REMOVE:-ok}" = fail ]; then return 1; fi
      rm -f -- "$ctr" ;;
    'ps -a --filter name=^/speedtest-center$ --format {{.Names}}')
      if [ "${MOCK_LIST:-ok}" = fail ]; then return 1; fi
      if [ -e "$ctr" ]; then printf '%s\n' speedtest-center; fi ;;
    *) printf 'unexpected docker command: %s\n' "$*" >&2; return 99 ;;
  esac
}
: > "$ctr"
new_journal
if MOCK_REMOVE=fail rel_settle; then
  if [ -e "$ctr" ]; then exit_msg=present; else exit_msg=absent; fi
  if [ -e "$txn" ]; then txn_msg=present; else txn_msg=absent; fi
  printf 'FAIL removal rejected but settle returned 0 (container=%s journal=%s)\n' "$exit_msg" "$txn_msg" >&2
  exit 1
fi
[ -e "$ctr" ] && [ -e "$txn" ] && [ ! -e "$pairs" ] || exit 1
echo 'ok removal failure retains uncommitted candidate and journal'
rel_settle
[ ! -e "$ctr" ] && [ ! -e "$txn" ] && [ ! -e "$pairs" ] || exit 1
echo 'ok subsequent successful removal clears candidate and journal'
: > "$ctr"
new_journal
if MOCK_LIST=fail rel_settle; then exit 1; fi
[ ! -e "$ctr" ] && [ -e "$txn" ] && [ ! -e "$pairs" ] || exit 1
echo 'ok inability to list containers preserves journal despite a successful delete'
MOCK_REMOVE=fail rel_settle
[ ! -e "$ctr" ] && [ ! -e "$txn" ] && [ ! -e "$pairs" ] || exit 1
echo 'ok exact empty inventory proves absence even when remove reported an error'
