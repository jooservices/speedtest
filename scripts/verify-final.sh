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
    evidence_parent="$(git rev-parse --path-format=absolute --git-common-dir)/ai-gates"
    evidence_root=
    if [[ ! -L $evidence_parent ]] &&
        (umask 077; mkdir -p -- "$evidence_parent") &&
        evidence_root=$(mktemp -d -- "$evidence_parent/speedtest-final.XXXXXXXX"); then
        echo "preflight: e2e evidence root $evidence_root"
    else
        echo "preflight: could not allocate retained e2e evidence" >&2
        exit 1
    fi
    final_status=0
    E2E_EVIDENCE_ROOT="$evidence_root" "$check" final || final_status=$?
    if (( final_status != 0 )); then
        if [[ -n $evidence_root ]]; then
            echo "preflight: final failed; e2e evidence kept at $evidence_root" >&2
        fi
        exit "$final_status"
    fi
    if [[ -n $evidence_root ]]; then
        if [[ -d $evidence_root && ! -L $evidence_root && ! -L $evidence_parent ]]; then
            rm -rf -- "$evidence_root" || echo "preflight: could not remove e2e evidence scratch" >&2
        else
            echo "preflight: could not verify ownership of e2e evidence scratch" >&2
        fi
    fi
fi
