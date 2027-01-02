# Remote (root) activation/recovery of a matched (image ID, release generation) pair.
# Bundled after verify-agent-generation.sh and stage-agent-generation.sh and run by prod.sh.
# Layout under ROOT: releases/<id>/ immutable verified generations (id = sha256 of sorted pins);
# release/ legacy dir (read only, imported once); state/{lock,pairs,txn,pins/<id>,in/<rid>/}.
# pairs is the commit point; txn marks an unsettled switch. No state is accepted on journal or readyz alone.
# An older image is started only when its migrations (label speedtest.schema) cover the newer one's, or when the
# operator attests it with --schema-verified, which is not a measurement. An unproven container is not left running.
ROOT=${SPEEDTEST_ROOT:-/opt/speedtest}
SLEEP=${SPEEDTEST_SLEEP:-3}
NAME=speedtest-center
MEMBERS=(SHA256SUMS release.json speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service)
SCHEMA_RE='^[0-9]+-[0-9a-f]{64}( [0-9]+-[0-9a-f]{64})*$'
SCHEMA_OK=0 FROM_IMG='' FROM_GEN='' ORIG_CID=''
PORT='' RID='' TXN_OPEN=0 RUN_CID='' IMP_CID='' IMP_ST='' IMP_PINS=''
CUR_IMG='' CUR_GEN='' PREV_IMG='' PREV_GEN='' TO_IMG='' TO_GEN=''
T_FROM_IMG='' T_FROM_GEN='' T_TO_IMG='' T_TO_GEN='' T_CID='' T_ORIG=''
declare -A DL=()

rel_log() { printf 'release: %s\n' "$1" >&2 || :; } # a lost log reader must not change what settlement does
rel_die() { rel_log "$1"; exit 1; }
rel_pair_ok() { [[ $1 =~ ^sha256:[0-9a-f]{64}$ ]] && [[ $2 =~ ^[0-9a-f]{64}$ ]]; } # IMG GEN; no legacy token
rel_conf() { # PORT AMD64_PATH ARM64_PATH UNIT_PATH
	local p
	{ [[ $1 =~ ^[1-9][0-9]{0,4}$ ]] && (($1 <= 65535)); } || return 1
	for p in "$2" "$3" "$4"; do [[ $p =~ ^/[A-Za-z0-9._/-]+$ ]] || return 1; done
	PORT=$1
	DL[speedtest-agent-linux-amd64]=$2 DL[speedtest-agent-linux-arm64]=$3 DL[speedtest-agent.service]=$4
	DL[SHA256SUMS]=/download/SHA256SUMS
}
rel_put() { # FILE CONTENT: atomic, durable replace
	local t
	t=$(mktemp "$ROOT/state/tmp.XXXXXX") || return 1
	if printf '%s\n' "$2" >"$t" && sync -- "$t" && mv -f -- "$t" "$1" && sync -f -- "$ROOT/state"; then return 0; fi
	rm -f -- "$t"
	return 1
}
rel_lock() {
	install -d -m 755 "$ROOT/releases" && install -d -m 700 "$ROOT/state" "$ROOT/state/in" "$ROOT/state/pins" || return 1
	exec 9>"$ROOT/state/lock" || return 1
	flock -n 9 || { rel_log 'another release operation holds the lock'; return 1; }
}
rel_unstage() { # unsealed or sealed-but-unmoved staging dirs (0555 blocks rm for the owner): chmod first
	find -P "$ROOT/releases" -maxdepth 1 -type d -name '.agent-stage.*' -exec chmod -R u+rwx -- {} + 2>/dev/null
	find -P "$ROOT/releases" -maxdepth 1 -type d -name '.agent-stage.*' -exec rm -rf -- {} +
}
rel_sweep() { # leftovers of crashed runs; only runs under the lock
	rel_unstage
	find "$ROOT/state" -maxdepth 1 -type f \( -name 'tmp.*' -o -name 'dl.*' \) -delete
	find "$ROOT/state/in" -mindepth 1 -maxdepth 1 -type d -mmin +1440 -exec rm -rf -- {} +
}
rel_read_pairs() { # 1 = no pairs file; sets CUR_* and PREV_*
	local k a b extra
	CUR_IMG='' CUR_GEN='' PREV_IMG='' PREV_GEN=''
	[ -f "$ROOT/state/pairs" ] || return 1
	while read -r k a b extra; do
		[ -z "$extra" ] || rel_die 'malformed pairs file'
		case $k in
		current) rel_pair_ok "$a" "$b" || rel_die 'bad current pair'; CUR_IMG=$a CUR_GEN=$b ;;
		previous) [ "$a" = none ] || { rel_pair_ok "$a" "$b" || rel_die 'bad previous pair'; PREV_IMG=$a PREV_GEN=$b; } ;;
		*) rel_die 'malformed pairs file' ;;
		esac
	done <"$ROOT/state/pairs"
	[ -n "$CUR_IMG" ] || rel_die 'pairs file lacks current'
}
rel_img_ok() { # exact immutable ID only; a tag never matches
	local id
	[[ $1 =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
	id=$(docker image inspect "$1" --format '{{.Id}}' 2>/dev/null) || return 1
	[ "$id" = "$1" ]
}

rel_schema() { docker image inspect "$1" --format '{{index .Config.Labels "speedtest.schema"}}' 2>/dev/null; }
rel_schema_covers() { # KEEP TRIED: TRIED ships no migration KEEP lacks, so it cannot have moved the schema past KEEP
	local keep tried m
	[ "$1" != "$2" ] || return 0
	keep=$(rel_schema "$1") && tried=$(rel_schema "$2") || return 1
	[[ $keep =~ $SCHEMA_RE && $tried =~ $SCHEMA_RE ]] || return 1
	for m in $tried; do [[ " $keep " == *" $m "* ]] || return 1; done
}
rel_keeps_current() { # NEW CURRENT: NEW holds every migration of a labelled CURRENT, unchanged
	local cur
	[ -n "$2" ] || return 0
	cur=$(rel_schema "$2") || return 1
	[[ $cur =~ $SCHEMA_RE ]] || return 0 # unlabelled current (first cutover): no label evidence to compare
	rel_schema_covers "$1" "$2"
}
rel_schema_gate() { [ "$SCHEMA_OK" = 1 ] || rel_schema_covers "$1" "$2"; } # OLDER NEWER
rel_build_ok() { # IMG DIR: the image holds the center and migrate binaries that DIR's SHA256SUMS was built with
	local got want
	got=$(docker run --rm --network none --entrypoint sha256sum "$1" \
		/usr/local/bin/speedtest-center /usr/local/bin/speedtest-migrate) || return 1
	want=$(awk '$2 == "speedtest-center-linux-amd64" { c = $1 } $2 == "speedtest-migrate-linux-amd64" { m = $1 }
		END { print c "  /usr/local/bin/speedtest-center"; print m "  /usr/local/bin/speedtest-migrate" }' "$2/SHA256SUMS") || return 1
	[ "$got" = "$want" ]
}

# ---- generation identity: retained pins, ID, full inventory
rel_pins_put() { # ID PINS: retain the canonical pin list for generation ID (content addressed, read only)
	local dst=$ROOT/state/pins/$1 t canon
	canon=$(LC_ALL=C sort -- "$2") || return 1
	if [ -e "$dst" ]; then
		{ [ -f "$dst" ] && [ ! -L "$dst" ] && [ "$(cat -- "$dst")" = "$canon" ]; } \
			|| { rel_log "retained pins differ for $1"; return 1; }
		return 0
	fi
	t=$(mktemp "$ROOT/state/tmp.XXXXXX") || return 1
	if printf '%s\n' "$canon" >"$t" && chmod 0444 -- "$t" && sync -- "$t" \
		&& mv -T -- "$t" "$dst" && sync -f -- "$ROOT/state/pins"; then return 0; fi
	rm -f -- "$t"
	return 1
}
rel_gen_verify() { # GEN: ID, retained pins, mode and full inventory, on every use
	local pins=$ROOT/state/pins/$1 dir=$ROOT/releases/$1 sum
	[[ $1 =~ ^[0-9a-f]{64}$ ]] || { rel_log 'bad generation ID'; return 1; }
	{ [ -f "$pins" ] && [ ! -L "$pins" ]; } || { rel_log "no retained pins for generation $1"; return 1; }
	sum=$(LC_ALL=C sort -- "$pins" | sha256sum) || return 1
	[ "${sum%% *}" = "$1" ] || { rel_log "retained pins do not match generation ID $1"; return 1; }
	{ [ -d "$dir" ] && [ ! -L "$dir" ] && [ "$(stat -c %a -- "$dir")" = 555 ]; } \
		|| { rel_log "generation directory missing or not sealed: $1"; return 1; }
	verify_agent_generation "$dir" "$pins"
}
rel_seal() { # STAGE ID: make read-only, then publish atomically
	local f
	for f in release.json SHA256SUMS speedtest-agent.service; do chmod 0444 -- "$1/$f" || return 1; done
	chmod 0555 -- "$1/speedtest-agent-linux-amd64" "$1/speedtest-agent-linux-arm64" "$1" || return 1
	sync -f -- "$1" && mv -T -- "$1" "$ROOT/releases/$2"
}
rel_stage() { # ARCHIVE PINS: prints the generation id; nothing live is touched
	local sum id st
	sum=$(LC_ALL=C sort -- "$2" | sha256sum) || return 1
	id=${sum%% *}
	if [ -e "$ROOT/releases/$id" ]; then
		rel_pins_put "$id" "$2" && rel_gen_verify "$id" || return 1
		printf '%s\n' "$id"
		return 0
	fi
	if ! st=$(stage_agent_generation "$ROOT/releases" "$1" "$2"); then rel_unstage; return 1; fi
	if ! { rel_pins_put "$id" "$2" && rel_seal "$st" "$id" && rel_gen_verify "$id"; }; then rel_unstage; return 1; fi
	printf '%s\n' "$id"
}

# ---- container identity and served bytes
rel_ready() { # liveness only; never sufficient on its own
	for _ in $(seq 1 40); do
		curl -fsS --max-time 5 -o /dev/null "http://127.0.0.1:$PORT/readyz" 2>/dev/null && return 0
		sleep "$SLEEP"
	done
	return 1
}
rel_served_ok() { # DIR: the served bytes must equal DIR's files, independent of readyz
	local dir=$1 n tmp ok
	rel_ready || return 1
	for n in speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service SHA256SUMS; do
		ok=false
		for _ in 1 2 3; do
			tmp=$(mktemp "$ROOT/state/dl.XXXXXX") || return 1
			if curl -fsS --proto '=http' --max-time 60 --max-filesize 268435456 -o "$tmp" \
				"http://127.0.0.1:$PORT${DL[$n]}" 2>/dev/null && cmp -s -- "$tmp" "$dir/$n"; then ok=true; fi
			rm -f -- "$tmp"
			[ "$ok" = true ] && break
			sleep "$SLEEP"
		done
		[ "$ok" = true ] || { rel_log "served download rejected: $n"; return 1; }
	done
}
rel_running_ok() { # IMG GEN [CID]: the actual container, not the journal
	local id img src want
	id=$(docker inspect "$NAME" --format '{{.Id}}' 2>/dev/null) || return 1
	[[ $id =~ ^[0-9a-f]{64}$ ]] || return 1
	[ "$(docker inspect "$NAME" --format '{{.State.Running}}' 2>/dev/null)" = true ] || return 1
	img=$(docker inspect "$NAME" --format '{{.Image}}' 2>/dev/null) || return 1
	src=$(docker inspect "$NAME" --format '{{range .Mounts}}{{if eq .Destination "/var/lib/speedtest/release"}}{{.Source}}{{end}}{{end}}' 2>/dev/null) || return 1
	want=$(realpath -- "$ROOT/releases/$2") || return 1
	[ "$img" = "$1" ] && [ "$src" = "$want" ] && { [ -z "${3:-}" ] || [ "$id" = "$3" ]; }
}
rel_run() { # IMG GEN: replace the container with exactly this pair; records RUN_CID (and in an open txn)
	local dir=$ROOT/releases/$2 cid
	{ [ -d "$dir" ] && [ ! -L "$dir" ]; } || return 1
	RUN_CID=''
	docker rm -f "$NAME" >/dev/null 2>&1 || true
	if docker inspect "$NAME" >/dev/null 2>&1; then rel_log 'old container still present'; return 1; fi
	cid=$(docker run -d --name "$NAME" --restart unless-stopped --network host \
		--env-file /etc/speedtest/center.env -e "SPEEDTEST_PORT=$PORT" \
		-e SPEEDTEST_RELEASE_DIR=/var/lib/speedtest/release -e SPEEDTEST_GEOLITE2_AUTO_UPDATE=false \
		-v speedtest-center-data:/var/lib/speedtest -v "$dir:/var/lib/speedtest/release:ro" \
		-v "$ROOT/geoip:/var/lib/speedtest/data/geoip" "$1") || return 1
	[[ $cid =~ ^[0-9a-f]{64}$ ]] || return 1
	RUN_CID=$cid
	if [ "$TXN_OPEN" = 1 ]; then rel_txn_put switching || return 1; fi
}
rel_run_verified() { # IMG GEN: run, then prove image, container ID, mount and served bytes
	rel_run "$1" "$2" || return 1
	rel_running_ok "$1" "$2" "$RUN_CID" || { rel_log 'container identity does not match the pair'; return 1; }
	rel_served_ok "$ROOT/releases/$2" || return 1
	rel_running_ok "$1" "$2" "$RUN_CID" || { rel_log 'container changed while it was verified'; return 1; }
}
rel_halt() { # stopped, not removed, so its logs remain
	local lst
	docker stop "$NAME" >/dev/null 2>&1 || true
	[ "$(docker inspect "$NAME" --format '{{.State.Running}}' 2>/dev/null)" = false ] && return 0
	lst=$(docker ps -a --filter "name=^/${NAME}\$" --format '{{.Names}}' 2>/dev/null) && [ -z "$lst" ] && return 0
	rel_log 'CRITICAL: the unproven container could not be stopped; stop it by hand'
	return 1
}
rel_proven() { # IMG GEN [CID]: exact image, generation mount and served bytes on the running container
	rel_gen_verify "$2" && rel_running_ok "$1" "$2" "${3:-}" && rel_served_ok "$ROOT/releases/$2" \
		&& rel_running_ok "$1" "$2" "${3:-}"
}
rel_restore() { # IMG GEN (empty IMG = nothing ran before): put the pair back and prove it
	if [ -z "$1" ]; then # initial install: absence must be proven by an exact, successful, empty listing
		local lst
		docker rm -f "$NAME" >/dev/null 2>&1 || true
		lst=$(docker ps -a --filter "name=^/${NAME}\$" --format '{{.Names}}' 2>/dev/null) \
			|| { rel_log 'cannot confirm the rejected container is gone'; return 1; }
		[ -z "$lst" ] || { rel_log 'rejected container could not be removed'; return 1; }
		return 0
	fi
	rel_img_ok "$1" || { rel_log "restore image missing by exact ID: $1"; return 1; }
	rel_gen_verify "$2" || return 1
	rel_run_verified "$1" "$2" || { rel_halt; return 1; }
}
rel_cur_proven() { # CUR_* is what is really running and serving
	rel_img_ok "$CUR_IMG" && rel_gen_verify "$CUR_GEN" || return 1
	if [ -n "$IMP_CID" ]; then # just adopted from the legacy mount in this locked run
		[ "$(docker inspect "$NAME" --format '{{.Id}}' 2>/dev/null)" = "$IMP_CID" ] || return 1
	else
		rel_running_ok "$CUR_IMG" "$CUR_GEN" || return 1
	fi
	rel_served_ok "$ROOT/releases/$CUR_GEN"
}

# ---- legacy adoption: verify, import as an immutable generation, never touch the container
rel_import_inner() {
	local out lst cid img src leg f id
	CUR_IMG='' CUR_GEN='' IMP_CID=''
	if ! out=$(docker inspect "$NAME" --format '{{.Id}}' 2>&1); then
		lst=$(docker ps -a --filter "name=^/${NAME}\$" --format '{{.Names}}' 2>/dev/null) \
			|| { rel_log "refusing legacy adoption: cannot inspect the container and cannot confirm its absence: $out"; return 1; }
		[ -z "$lst" ] && return 0 # successful exact-name listing is empty: nothing ran before, initial install
		if [ "$lst" = "$NAME" ]; then rel_log "refusing legacy adoption: container exists but cannot be inspected: $out"
		else rel_log 'refusing legacy adoption: malformed container listing'; fi
		return 1
	fi
	cid=$out
	[[ $cid =~ ^[0-9a-f]{64}$ ]] || { rel_log 'refusing legacy adoption: unreadable container ID'; return 1; }
	[ "$(docker inspect "$NAME" --format '{{.State.Running}}' 2>/dev/null)" = true ] \
		|| { rel_log 'refusing legacy adoption: container is not running'; return 1; }
	img=$(docker inspect "$NAME" --format '{{.Image}}' 2>/dev/null) || return 1
	rel_img_ok "$img" || { rel_log 'refusing legacy adoption: running image is not an exact present image ID'; return 1; }
	src=$(docker inspect "$NAME" --format '{{range .Mounts}}{{if eq .Destination "/var/lib/speedtest/release"}}{{.Source}}{{end}}{{end}}' 2>/dev/null) || return 1
	{ [ -d "$ROOT/release" ] && [ ! -L "$ROOT/release" ]; } || { rel_log 'refusing legacy adoption: no legacy directory'; return 1; }
	leg=$(realpath -- "$ROOT/release") || return 1
	[ "$src" = "$leg" ] || { rel_log "refusing legacy adoption: release mount is not the legacy directory: $src"; return 1; }
	[ "$(find -P "$leg" -mindepth 1 -maxdepth 1 -printf '%y %f\n' | LC_ALL=C sort)" \
		= "$(printf 'f %s\n' "${MEMBERS[@]}" | LC_ALL=C sort)" ] \
		|| { rel_log 'refusing legacy adoption: directory is not exactly the five regular release files'; return 1; }
	IMP_ST=$(mktemp -d "$ROOT/releases/.agent-stage.XXXXXXXX") || return 1
	IMP_PINS=$(mktemp "$ROOT/state/tmp.XXXXXX") || return 1
	for f in "${MEMBERS[@]}"; do cat -- "$leg/$f" >"$IMP_ST/$f" || { rel_log 'refusing legacy adoption: copy failed'; return 1; }; done
	chmod 0755 "$IMP_ST/speedtest-agent-linux-amd64" "$IMP_ST/speedtest-agent-linux-arm64" || return 1
	( cd "$IMP_ST" && sha256sum -- "${MEMBERS[@]}" | LC_ALL=C sort -k2 >"$IMP_PINS" ) \
		|| { rel_log 'refusing legacy adoption: hashing failed'; return 1; }
	verify_agent_generation "$IMP_ST" "$IMP_PINS" \
		|| { rel_log 'refusing legacy adoption: legacy files are not a consistent release'; return 1; }
	for f in "${MEMBERS[@]}"; do
		cmp -s -- "$IMP_ST/$f" "$leg/$f" || { rel_log 'refusing legacy adoption: legacy directory changed during the copy'; return 1; }
	done
	rel_build_ok "$img" "$IMP_ST" \
		|| { rel_log 'refusing legacy adoption: the running image and the legacy files are not the same build'; return 1; }
	rel_served_ok "$IMP_ST" || { rel_log 'refusing legacy adoption: the running container does not serve the legacy files'; return 1; }
	[ "$(docker inspect "$NAME" --format '{{.Id}}' 2>/dev/null)" = "$cid" ] \
		|| { rel_log 'refusing legacy adoption: container changed during verification'; return 1; }
	id=$(LC_ALL=C sort -- "$IMP_PINS" | sha256sum) || return 1
	id=${id%% *}
	rel_pins_put "$id" "$IMP_PINS" || return 1
	if [ -e "$ROOT/releases/$id" ]; then rel_gen_verify "$id" || return 1; else rel_seal "$IMP_ST" "$id" || return 1; fi
	rel_gen_verify "$id" || return 1
	CUR_IMG=$img CUR_GEN=$id IMP_CID=$cid
}
rel_bootstrap() { # CUR_* from pairs, else import the legacy mount (or nothing ran before)
	local rc=0
	rel_read_pairs && return 0
	IMP_ST='' IMP_PINS=''
	rel_import_inner || rc=1
	if [ -n "$IMP_ST" ]; then chmod -R u+rwx -- "$IMP_ST" 2>/dev/null; rm -rf -- "$IMP_ST"; fi
	[ -z "$IMP_PINS" ] || rm -f -- "$IMP_PINS"
	[ "$rc" = 0 ] || { CUR_IMG='' CUR_GEN='' IMP_CID=''; }
	return "$rc"
}

# ---- transaction
rel_txn_put() {
	rel_put "$ROOT/state/txn" "phase $1
from ${FROM_IMG:-none}${FROM_IMG:+ $FROM_GEN}
to $TO_IMG $TO_GEN
cid ${RUN_CID:-none}
orig ${ORIG_CID:-none}"
}
rel_cid_field() { [ -z "$2" ] && { [ "$1" = none ] || [[ $1 =~ ^[0-9a-f]{64}$ ]]; }; } # VALUE EXTRA
rel_txn_field() { # KEY VALUE [SECOND]: one journal line, understood exactly or refused
	case $1 in
	phase) [ "$2 $3" = 'switching ' ] || rel_die 'bad txn phase' ;;
	from)
		[ "$2 $3" != 'none ' ] || return 0
		rel_pair_ok "$2" "$3" || rel_die 'bad txn from'
		T_FROM_IMG=$2 T_FROM_GEN=$3 ;;
	to) rel_pair_ok "$2" "$3" || rel_die 'bad txn to'; T_TO_IMG=$2 T_TO_GEN=$3 ;;
	cid) rel_cid_field "$2" "$3" || rel_die 'bad txn cid'; T_CID=${2#none} ;;
	orig) rel_cid_field "$2" "$3" || rel_die 'bad txn orig'; T_ORIG=${2#none} ;;
	*) rel_die 'malformed txn' ;;
	esac
}
rel_txn_read() { # "orig" is absent from an older journal, which therefore never counts as untouched
	local k a b extra seen=' '
	T_FROM_IMG='' T_FROM_GEN='' T_TO_IMG='' T_TO_GEN='' T_CID='' T_ORIG=''
	while read -r k a b extra; do
		{ [ -z "$extra" ] && [[ $seen != *" $k "* ]]; } || rel_die 'malformed txn'
		seen+="$k "
		rel_txn_field "$k" "$a" "$b"
	done <"$ROOT/state/txn"
	for k in phase from to cid; do [[ $seen == *" $k "* ]] || rel_die "txn lacks $k"; done
}
rel_same_container() { # CID IMG: that very container, running that image
	[ "$(docker inspect "$NAME" --format '{{.Id}}' 2>/dev/null)" = "$1" ] \
		&& [ "$(docker inspect "$NAME" --format '{{.State.Running}}' 2>/dev/null)" = true ] \
		&& [ "$(docker inspect "$NAME" --format '{{.Image}}' 2>/dev/null)" = "$2" ]
}
rel_untouched() { # HAVE_PAIRS: the original container was never removed, so nothing else can have run under NAME
	[ -n "$T_ORIG" ] && [ -n "$T_FROM_IMG" ] || return 1
	[ "$1" = 0 ] || { [ "$CUR_IMG" = "$T_FROM_IMG" ] && [ "$CUR_GEN" = "$T_FROM_GEN" ]; } || return 1
	rel_same_container "$T_ORIG" "$T_FROM_IMG" && rel_gen_verify "$T_FROM_GEN" \
		&& rel_served_ok "$ROOT/releases/$T_FROM_GEN" && rel_same_container "$T_ORIG" "$T_FROM_IMG"
}
rel_settle_committed() { # pairs already names the attempted pair: prove it on the real container, else rebuild it
	if rel_proven "$T_TO_IMG" "$T_TO_GEN" "$T_CID"; then
		rel_log 'committed pair proven on the running container'
		return 0
	fi
	rel_log 'running container does not prove the committed pair; rebuilding it'
	rel_restore "$T_TO_IMG" "$T_TO_GEN" || { rel_log 'RECOVERY FAILED; txn kept, rerun recover'; return 1; }
}
rel_hold() { # [NEWER_IMG NEWER_GEN]: keep the journal; only the proven attempted pair or this newer one stays running
	rel_log 'HELD: schema compatibility is not proven, so the older image is not started; txn kept'
	rel_log 'follow migrations/README.md, then run: prod.sh recover --schema-verified'
	rel_proven "$T_TO_IMG" "$T_TO_GEN" "$T_CID" && return 0
	[ "$#" -eq 2 ] && rel_proven "$1" "$2" && return 0
	rel_halt
}
rel_settle_forward() { # no proven pair to go back to (rollback from a broken current): finish the rollback
	rel_schema_gate "$T_TO_IMG" "$CUR_IMG" || { rel_hold "$CUR_IMG" "$CUR_GEN"; return 1; }
	rel_log 'finishing the rollback to the verified previous pair'
	rel_restore "$T_TO_IMG" "$T_TO_GEN" || { rel_log 'RECOVERY FAILED; txn kept, rerun recover'; return 1; }
	rel_put "$ROOT/state/pairs" "current $T_TO_IMG $T_TO_GEN
previous none"
}
rel_settle_back() { # HAVE_PAIRS: restore "from", but never start an image the schema may have moved past
	if [ -n "$T_FROM_IMG" ] && ! rel_schema_gate "$T_FROM_IMG" "$T_TO_IMG"; then
		rel_hold # "from" is the older image the gate rejected: matching bytes do not make it safe to leave running
		return 1
	fi
	rel_log 'restoring the previous pair'
	rel_restore "$T_FROM_IMG" "$T_FROM_GEN" || { rel_log 'RESTORE FAILED; txn kept, rerun recover'; return 1; }
	if [ "$1" = 0 ] && [ -n "$T_FROM_IMG" ]; then # proven imported pair becomes the recorded current
		rel_put "$ROOT/state/pairs" "current $T_FROM_IMG $T_FROM_GEN
previous none"
	fi
}
rel_settle() { # an unsettled txn is cleared only after one of the paths above proves a pair
	local have=0
	rel_txn_read
	rel_read_pairs && have=1
	if [ "$have" = 1 ] && [ "$CUR_IMG" = "$T_TO_IMG" ] && [ "$CUR_GEN" = "$T_TO_GEN" ]; then
		rel_settle_committed || return 1
	elif rel_untouched "$have"; then # no pair is written: a legacy source keeps its own mount until it is adopted again
		rel_log 'original container untouched: the attempted image never ran; nothing to restore'
	elif [ "$have" = 1 ] && [ -z "$T_FROM_IMG" ]; then
		rel_settle_forward || return 1
	else
		rel_settle_back "$have" || return 1
	fi
	rm -f -- "$ROOT/state/txn"
}
rel_switch() { # IMG GEN MODE(strict|any): promote only after identity and served bytes pass
	local pimg='' pgen=''
	TO_IMG=$1 TO_GEN=$2 RUN_CID=''
	rel_img_ok "$1" || { rel_log "image not present by exact ID: $1"; return 1; }
	rel_gen_verify "$2" || return 1
	if [ "$1" = "$CUR_IMG" ] && [ "$2" = "$CUR_GEN" ] && [ -z "$IMP_CID" ]; then
		rel_log 'pair already current; re-validating only'
		rel_running_ok "$1" "$2" && rel_served_ok "$ROOT/releases/$2"
		return
	fi
	if [ -n "$CUR_IMG" ]; then
		if rel_cur_proven; then pimg=$CUR_IMG pgen=$CUR_GEN
		elif [ "${3:-strict}" = strict ]; then
			rel_log 'current pair is not proven by the running container; refusing before any change'
			return 1
		else rel_log 'current pair is unproven; no rollback target will be recorded'; fi
	fi
	# Tags only protect the images from prune; every run and restore uses the exact ID.
	if [ -n "$pimg" ]; then docker tag "$pimg" "speedtest-center:keep-${pimg#sha256:}" || return 1; fi
	docker tag "$1" "speedtest-center:keep-${1#sha256:}" || return 1
	FROM_IMG=$pimg FROM_GEN=$pgen
	ORIG_CID=$(docker inspect "$NAME" --format '{{.Id}}' 2>/dev/null) || ORIG_CID='' # journalled before any removal
	[[ $ORIG_CID =~ ^[0-9a-f]{64}$ ]] || ORIG_CID=''
	rel_txn_put switching || return 1
	TXN_OPEN=1
	if rel_run_verified "$1" "$2" && rel_put "$ROOT/state/pairs" "current $1 $2
previous ${pimg:-none}${pimg:+ $pgen}"; then
		TXN_OPEN=0
		IMP_CID=''
		rm -f -- "$ROOT/state/txn"
		return 0
	fi
	rel_log 'activation failed'
	TXN_OPEN=0
	rel_settle
	return 1
}
rel_activate() { # IMG
	local inbox=$ROOT/state/in/$RID gen
	[[ $1 =~ ^sha256:[0-9a-f]{64}$ ]] || { rel_log 'bad image ID'; return 1; }
	{ [ -f "$inbox/release.tar" ] && [ ! -L "$inbox/release.tar" ] && [ -f "$inbox/pins" ] && [ ! -L "$inbox/pins" ]; } \
		|| { rel_log 'inbox incomplete'; return 1; }
	gen=$(rel_stage "$inbox/release.tar" "$inbox/pins") || return 1
	rel_build_ok "$1" "$ROOT/releases/$gen" || { rel_log 'image and agent bundle are not the same build'; return 1; }
	rel_bootstrap || return 1
	rel_keeps_current "$1" "$CUR_IMG" \
		|| { rel_log 'schema compatibility is not proven: the image lacks or alters a current migration; nothing changed'; return 1; }
	rel_switch "$1" "$gen" strict
}
rel_rollback() {
	rel_read_pairs || { rel_log 'no recorded pairs; nothing to roll back to'; return 1; }
	[ -n "$PREV_IMG" ] || { rel_log 'no previous pair recorded'; return 1; }
	if ! rel_schema_gate "$PREV_IMG" "$CUR_IMG"; then
		rel_log 'schema compatibility is not proven, so rollback changed nothing'
		rel_log 'follow migrations/README.md, then run: prod.sh rollback --schema-verified'
		return 1
	fi
	rel_switch "$PREV_IMG" "$PREV_GEN" any
}
rel_recover() { # after settling: the current pair must be what actually runs and serves
	rel_read_pairs || { rel_log 'nothing pending'; return 0; }
	if rel_cur_proven; then rel_log 'running container proves the current pair'; else
		rel_log 'running container does NOT prove the current pair'; return 1
	fi
}
rel_on_signal() { rel_log 'interrupted'; exit 143; }
rel_on_exit() {
	trap '' HUP INT TERM
	if [ "$TXN_OPEN" = 1 ]; then TXN_OPEN=0; rel_settle || true; fi
	if [[ $RID =~ ^[0-9]+-[0-9]+$ ]]; then rm -rf -- "${ROOT:?}/state/in/$RID"; fi
	return 0
}
release_main() { # CMD PORT AMD64_PATH ARM64_PATH UNIT_PATH RID [IMAGE_ID]
	local cmd=${1:-}
	[ "$#" -ge 6 ] || rel_die 'usage: CMD PORT AMD64_PATH ARM64_PATH UNIT_PATH RID [IMAGE_ID]'
	rel_conf "$2" "$3" "$4" "$5" || rel_die 'bad PORT or download path'
	[[ $6 =~ ^[0-9]+-[0-9]+$ ]] || rel_die 'bad RID'
	RID=$6
	trap '' PIPE # a dropped SSH session closes stderr; restore and halt must still run
	trap rel_on_signal HUP INT TERM
	trap rel_on_exit EXIT
	rel_lock || return 1
	rel_sweep
	[ "$cmd" != recover-schema-verified ] || SCHEMA_OK=1
	if [ -e "$ROOT/state/txn" ]; then rel_settle || return 1; fi
	case $cmd in
	activate) [ -n "${7:-}" ] || rel_die 'activate needs an image ID'; rel_activate "$7" ;;
	rollback) rel_rollback ;;
	rollback-schema-verified) SCHEMA_OK=1; rel_rollback ;; # set after settling: it attests this rollback only
	recover | recover-schema-verified) rel_recover ;;
	*) rel_die "unknown command: $cmd" ;;
	esac
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	set -uo pipefail
	release_main "$@"
fi
