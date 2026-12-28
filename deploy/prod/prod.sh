#!/usr/bin/env bash
# Deploy the command center to the production host over SSH. Run from the repository root.
#
#   prod.sh deploy     build (make release), ship image + agent generation, activate as one matched pair
#   prod.sh rollback   switch back to the previous matched (image ID, generation) pair
#   prod.sh rollback --schema-verified | recover --schema-verified
#                      start an older image whose schema compatibility is not proven: you attest that you verified
#                      it; nothing is measured
#   prod.sh recover    settle an interrupted activation (durable transaction resolution)
#   prod.sh status     container state, recorded pairs/txn and the last container log lines
#   prod.sh logs       follow the container logs
#
# Host settings live in /etc/speedtest/center.env on the host (root, mode 0600); this script never reads or prints them.
# Overrides: PROD_HOST (default joos@192.168.10.10), PROD_PORT (18090), PROD_VERSION (git describe).
# Download paths are the center's canonical /download/<artifact> routes and are fixed here, not configurable.
# Only the remote activation helper changes the live (image, generation) pair; this script never runs
# docker rm/run/tag and never writes /opt/speedtest/release.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

HOST="${PROD_HOST:-joos@192.168.10.10}"
PORT="${PROD_PORT:-18090}"
VERSION="${PROD_VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
NAME=speedtest-center
STATE=/opt/speedtest/state
GEOIP=/opt/speedtest/geoip
DL_AMD64=/download/speedtest-agent-linux-amd64
DL_ARM64=/download/speedtest-agent-linux-arm64
DL_UNIT=/download/speedtest-agent.service
LIBS=(deploy/prod/lib/verify-agent-generation.sh deploy/prod/lib/stage-agent-generation.sh deploy/prod/lib/release-activate.sh)
MEMBERS=(release.json SHA256SUMS speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service)
TAG_RE='^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$'
IMG_RE='^sha256:[0-9a-f]{64}$'
work='' rid='' inbox=0 REL_VERSION=''

die() { echo "prod.sh: $*" >&2; exit 2; }
remote() { ssh -o BatchMode=yes -o ConnectTimeout=15 -- "$HOST" "$@"; }

cleanup() {
	local rc=$?
	trap - EXIT
	[ -z "$work" ] || rm -rf -- "$work"
	# Only an inbox the helper never took over (inbox=1) is removed here; the helper removes its own.
	if [ "$inbox" = 1 ]; then remote "sudo -n rm -rf -- $STATE/in/$rid" >/dev/null 2>&1 || true; fi
	exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

check_conf() { # everything below is interpolated into remote commands: accept plain tokens only
	local p
	[[ $HOST =~ ^([A-Za-z0-9_][A-Za-z0-9._-]*@)?[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die "bad PROD_HOST"
	{ [[ $PORT =~ ^[1-9][0-9]{0,4}$ ]] && ((PORT <= 65535)); } || die "bad PROD_PORT (decimal 1..65535)"
	for p in "$DL_AMD64" "$DL_ARM64" "$DL_UNIT"; do
		[[ $p =~ ^/download/[A-Za-z0-9._-]+$ ]] || die "bad download path: $p"
	done
}
check_version() {
	REL_VERSION="${VERSION#v}"
	[[ $VERSION =~ $TAG_RE && $REL_VERSION =~ $TAG_RE ]] || die "PROD_VERSION is not a safe Docker tag: $VERSION"
}
need_local() {
	local t
	for t in "$@"; do command -v "$t" >/dev/null 2>&1 || die "missing local tool: $t"; done
}
preflight_remote() { # fail before anything is uploaded or switched
	remote "sudo -n bash -s" <<'EOF' || die "remote preflight failed; nothing was changed"
miss=0
for t in bash docker python3 sha256sum tar curl flock mktemp install sort cut head rm awk; do
	command -v "$t" >/dev/null 2>&1 || { echo "host is missing: $t" >&2; miss=1; }
done
[ "$miss" = 0 ] || exit 1
python3 -I -c 'import json, hashlib' || { echo "host python3 is unusable" >&2; exit 1; }
docker info >/dev/null 2>&1 || { echo "host docker daemon is unreachable" >&2; exit 1; }
EOF
}
init_work() { work="$(mktemp -d)"; }

put() { # LOCAL REMOTE_PATH: new root-owned 0600 file (noclobber), byte-exact or the command fails
	local want
	want=$(sha256sum <"$1")
	want=${want%% *}
	remote "sudo -n bash -c 'set -C; umask 077; cat >\"\$0\" && h=\$(sha256sum <\"\$0\") && [ \"\${h%% *}\" = $want ]' $2" <"$1"
}
ship_bundle() { # sets rid; uploads verifier + stager + activator as one script into a fresh private inbox
	local f
	for f in "${LIBS[@]}"; do { [ -f "$f" ] && [ ! -L "$f" ]; } || die "missing helper: $f"; done
	rid="$(date +%s)-$$"
	{ printf '#!/usr/bin/env bash\n'; cat "${LIBS[@]}"; } >"$work/bundle.sh"
	bash -n "$work/bundle.sh" || die "helper bundle has a syntax error"
	remote "sudo -n bash -c 'umask 077 && install -d -m 700 $STATE $STATE/in && mkdir -m 700 $STATE/in/$rid'"
	inbox=1
	put "$work/bundle.sh" "$STATE/in/$rid/bundle.sh"
}
run_helper() { # VERB [IMAGE_ID]
	local args=("$1" "$PORT" "$DL_AMD64" "$DL_ARM64" "$DL_UNIT" "$rid")
	[ "$#" -lt 2 ] || args+=("$2")
	inbox=0 # from here the helper owns and removes the inbox
	remote "sudo -n bash $STATE/in/$rid/bundle.sh ${args[*]}"
}
schema_label() { # one "<version>-<sha256>" per migration the build embeds
	local f h out=''
	for f in migrations/*.sql; do
		h=$(sha256sum <"$f") || return 1
		f=${f##*/}
		out+="${out:+ }${f%%_*}-${h%% *}"
	done
	printf '%s\n' "$out"
}
pending_hint() { echo "the helper restored the previous pair or left a transaction pending: check '$0 status', then run '$0 recover'" >&2; }

cmd_deploy() {
	local tag want_id got_id uid m ctx dist schema
	check_version
	tag="speedtest-center:$VERSION"
	need_local ssh docker make python3 tar sha256sum sort
	preflight_remote
	# The image and the archive come from one private build; a concurrent build in ./dist cannot reach either.
	init_work
	ctx=$work/ctx dist=$work/ctx/dist
	mkdir -p "$ctx/deploy/prod"
	cp deploy/prod/entrypoint.sh "$ctx/deploy/prod/entrypoint.sh"
	schema="$(schema_label)"
	make release VERSION="$REL_VERSION" DIST="$dist"
	for m in "${MEMBERS[@]}"; do { [ -f "$dist/$m" ] && [ ! -L "$dist/$m" ]; } || die "$m missing after make release"; done
	(cd "$dist" && sha256sum -c --quiet SHA256SUMS) || die "SHA256SUMS does not match the build"
	docker build -f deploy/prod/Dockerfile --label "speedtest.schema=$schema" -t "$tag" "$ctx"
	want_id="$(docker image inspect "$tag" --format '{{.Id}}')"
	[[ $want_id =~ $IMG_RE ]] || die "unexpected image ID: $want_id"
	# Archive identity: pins come from the bytes of the archive that is shipped, not from the build directory.
	tar -C "$dist" -cf "$work/release.tar" "${MEMBERS[@]}"
	[ "$(tar -tf "$work/release.tar" | LC_ALL=C sort)" = "$(printf '%s\n' "${MEMBERS[@]}" | LC_ALL=C sort)" ] ||
		die "archive members differ from the expected list"
	mkdir "$work/x"
	tar -C "$work/x" -xf "$work/release.tar"
	(cd "$work/x" && sha256sum "${MEMBERS[@]}") | LC_ALL=C sort -k2 >"$work/pins"
	# Image identity: the host must hold exactly this image ID after the load.
	docker save "$tag" | remote "sudo -n docker load" >/dev/null
	got_id="$(remote "sudo -n docker image inspect $want_id --format '{{.Id}}'")"
	[ "$got_id" = "$want_id" ] || { echo "image ID differs after transfer: $want_id vs $got_id" >&2; exit 1; }
	# The built-in DB-IP Lite updater writes the geolocation databases, so the directory belongs to the container user.
	uid="$(docker run --rm --network none --entrypoint id "$want_id" -u speedtest)"
	{ [[ $uid =~ ^[1-9][0-9]{0,9}$ ]] && ((uid <= 4294967294)); } || die "unexpected container uid: $uid"
	remote "sudo -n bash -c '[ ! -L $GEOIP ] && install -d -m 755 $GEOIP && chown -R $uid $GEOIP'"
	# Agent files go to the private inbox only; the helper stages and verifies them. The live mount is never written.
	ship_bundle
	put "$work/release.tar" "$STATE/in/$rid/release.tar"
	put "$work/pins" "$STATE/in/$rid/pins"
	run_helper activate "$want_id" || { echo "activation failed" >&2; pending_hint; exit 1; }
}
cmd_pairop() { # rollback | recover, each optionally -schema-verified
	need_local ssh sha256sum
	preflight_remote
	init_work
	ship_bundle
	run_helper "$1" || { echo "$1 failed" >&2; pending_hint; exit 1; }
}
cmd_status() {
	remote "sudo -n bash -s -- $NAME $STATE" <<'EOF'
n=$1 s=$2
docker ps -a --filter "name=^${n}\$" --format 'table {{.Names}}\t{{.Status}}\t{{.Image}}'
for f in pairs txn; do
	if [ -f "$s/$f" ] && [ ! -L "$s/$f" ]; then echo "== $f"; head -c 4096 "$s/$f"; else echo "== $f: absent"; fi
done
[ ! -e "$s/txn" ] || echo "unsettled transaction: run recover"
docker logs --tail 15 "$n" 2>&1 | cut -c1-220
EOF
}

usage="usage: $0 deploy|rollback [--schema-verified]|recover [--schema-verified]|status|logs"
[ "$#" -le 1 ] || [[ $* =~ ^(rollback|recover)\ --schema-verified$ ]] || die "$usage"
check_conf
case "${1:-status}" in
deploy) cmd_deploy ;;
rollback) cmd_pairop "rollback${2:+-schema-verified}" ;;
recover) cmd_pairop "recover${2:+-schema-verified}" ;;
status) cmd_status ;;
logs) remote "sudo -n docker logs -f --tail 100 $NAME" ;;
*) die "$usage" ;;
esac
