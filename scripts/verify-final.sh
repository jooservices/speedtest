#!/usr/bin/env bash
# Run from a Speedtest checkout. Only the Workspace final command can issue a push proof.
set -euo pipefail

if (( $# > 1 )) || [[ ${1:-} != "" && $1 != --preflight-only ]]; then
    echo "usage: scripts/verify-final.sh [--preflight-only]" >&2
    exit 2
fi

check="${WORKSPACES_ROOT:-$HOME/Workspaces}/scripts/dev/check"
cd "$(git rev-parse --show-toplevel)"
revision=$(git rev-parse HEAD)
assert_candidate() {
    local current changes
    changes=$(git status --porcelain --untracked-files=normal)
    current=$(git rev-parse HEAD)
    if [[ $current != "$revision" || -n $changes ]]; then
        echo "preflight: dirty tree or HEAD changed from $revision, refusing final" >&2
        exit 1
    fi
}

# Worktrees share the lint process lock and the host used for the latency measurement.
exec 9>"$(git rev-parse --git-common-dir)/speedtest-final.lock"
flock -n 9 || { echo "preflight: another Speedtest check is active" >&2; exit 1; }
assert_candidate
echo "preflight: checking $revision"
log=$(mktemp)
trap 'rm -f "$log"' EXIT
status=0
"$check" quick | tee "$log" || status=$?

# Run the mandatory gates that quick did not exercise, even if another gate failed.
for stage in lint test-matrix; do
    if ! grep -Eq "^$stage: (OK|FAILED) \(" "$log"; then
        assert_candidate
        fallback_status=0
        "$check" run "$stage" --all || fallback_status=$?
        if (( status == 0 )); then
            status=$fallback_status
        fi
    fi
done
assert_candidate
if (( status != 0 )); then
    exit "$status"
fi
echo "preflight: passed $revision"
if [[ ${1:-} != --preflight-only ]]; then
    "$check" final
fi
