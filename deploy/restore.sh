#!/usr/bin/env bash
# Restore a backup made by backup.sh into the database named by SPEEDTEST_DB_NAME.
# Destructive: existing objects are dropped. Stop the center first, and confirm
# by passing the database name as the second argument.
# Usage: deploy/restore.sh <dump-file> <database-name>
set -euo pipefail
dump="${1:?dump file}"; confirm="${2:?repeat the target database name to confirm}"
: "${SPEEDTEST_DB_NAME:?set SPEEDTEST_DB_NAME}"
[ "$confirm" = "$SPEEDTEST_DB_NAME" ] || { echo "confirmation does not match SPEEDTEST_DB_NAME" >&2; exit 2; }
export PGPASSWORD="${SPEEDTEST_DB_PASSWORD:-}"
start=$(date +%s)
connection=(-h "${SPEEDTEST_DB_HOST:-127.0.0.1}" -p "${SPEEDTEST_DB_PORT:-5432}"
  -U "${SPEEDTEST_DB_USER:-speedtest}" -d "$SPEEDTEST_DB_NAME")
scratch=$(mktemp -d)
trap 'rm -f -- "$scratch/extensions" "$scratch/archive-list" "$scratch/restore-list"; rmdir -- "$scratch"' EXIT

pg_restore --list -- "$dump" >"$scratch/archive-list"
psql "${connection[@]}" -XAt -v ON_ERROR_STOP=1 -c \
  "SELECT extname FROM pg_extension WHERE NOT pg_has_role(extowner, 'USAGE')" >"$scratch/extensions"

# The restore role cannot drop or change extensions owned by another role.
awk '
  BEGIN {
    catalog = "^[0-9]+;[[:space:]]+[0-9]+[[:space:]]+[0-9]+[[:space:]]+"
    extension = "(EXTENSION[[:space:]]+-|COMMENT[[:space:]]+-[[:space:]]+EXTENSION)[[:space:]]+"
  }
  FILENAME == ARGV[1] { preserve[$0] = 1; next }
  {
    name = $0
    if (sub(catalog extension, "", name)) {
      sub(/[[:space:]]+$/, "", name)
      if (name in preserve) next
    }
    print
  }
' "$scratch/extensions" "$scratch/archive-list" >"$scratch/restore-list"

pg_restore "${connection[@]}" --use-list="$scratch/restore-list" \
  --clean --if-exists --no-owner --single-transaction -- "$dump"
echo "restore ok into $SPEEDTEST_DB_NAME in $(( $(date +%s) - start ))s; start the center and check /readyz"
