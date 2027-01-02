#!/usr/bin/env bash
# Fixture-only harness: fake docker/curl, private mktemp root. Never touches a host.
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
lib="$here/../lib"
base=${TMPDIR:-/tmp}; base=${base%/}
T=$(mktemp -d "$base/rel-test.XXXXXXXX") || exit 2
unlock_tree() { # restore u+rwx on directories only, and only inside our own private root
	case $1 in "$T"|"$T"/?*) ;; *) return 1 ;; esac
	{ [ -d "$1" ] && [ ! -L "$1" ] && [ -O "$1" ]; } || return 1
	find -P "$1" -xdev -type d ! -perm -u+rwx -exec chmod u+rwx -- {} +
}
wipe() { unlock_tree "$1" && rm -rf -- "$1"; }
trap 'wipe "$T"' EXIT
export SPEEDTEST_ROOT="$T/root" SPEEDTEST_SLEEP=0 FAKE="$T/fake" PATH="$T/bin:$PATH"
ROOT=$SPEEDTEST_ROOT
PLAN=280 # hand-derived; if the first green run prints another total, read every ok line before changing it
PASS=0 FAILN=0
t() { local d=$1; shift; if "$@"; then PASS=$((PASS + 1)); echo "ok   $d"; else FAILN=$((FAILN + 1)); echo "FAIL $d"; fi; }
inv() { ! "$@"; } # real inverse status of the command

mkdir -p "$T/bin"
cat >"$T/bin/docker" <<'EOF'
#!/usr/bin/env bash
f=$FAKE
case $1 in
rm) if [ -n "${FAKE_KILL_RM:-}" ] && [ -f "$f/pid" ]; then kill -KILL "$(cat "$f/pid")"; exit 0; fi # dies before removal
	rm -f "$f/container" "$f/stopped" ;;
stop) [ -z "${FAKE_STOP_FAIL:-}" ] || exit 1
	[ ! -f "$f/container" ] || : >"$f/stopped" ;;
tag) ;;
run) if [ "$2" = --rm ]; then # binaries baked into the image; default = the pair every mkdist lists
		img=$7
		if [ -f "$f/bin.${img#sha256:}" ]; then cat "$f/bin.${img#sha256:}"
		else printf '%064d  /usr/local/bin/speedtest-center\n%064d  /usr/local/bin/speedtest-migrate\n' 1 2; fi
		exit 0
	fi
	src=''
	for a in "$@"; do case $a in *:/var/lib/speedtest/release:ro) src=${a%%:/var/lib/speedtest/release:ro} ;; esac; done
	n=$(( $(cat "$f/n" 2>/dev/null || echo 0) + 1 )); echo "$n" >"$f/n"
	cid=$(printf '%064x' "$n")
	rm -f "$f/stopped"
	printf '%s %s %s\n' "${!#}" "$src" "$cid" >"$f/container"; printf '%s\n' "$cid" ;;
inspect) [ -z "${FAKE_INSPECT_FAIL:-}" ] || { echo "error: no such object: $2" >&2; exit 1; }
	[ -f "$f/container" ] || { echo "error: no such object: $2" >&2; exit 1; }
	read -r img src cid <"$f/container"
	case $* in
	*.Mounts*) printf '%s\n' "$src" ;;
	*State.Running*) if [ -f "$f/stopped" ]; then echo false; else echo true; fi ;;
	*'{{.Id}}'*) printf '%s\n' "$cid" ;;
	*) printf '%s\n' "$img" ;;
	esac ;;
ps) echo ps >>"$f/ps.log"
	[ -z "${FAKE_PS_FAIL:-}" ] || { echo "error during connect: daemon unavailable" >&2; exit 1; }
	flt='' all=''
	for a in "$@"; do case $a in -a) all=1 ;; 'name=^/speedtest-center$') flt=1 ;; esac; done
	[ -n "$all" ] && [ -n "$flt" ] || exit 2
	if [ -n "${FAKE_PS_OUT+x}" ]; then printf '%s\n' "$FAKE_PS_OUT"; elif [ -f "$f/container" ]; then echo speedtest-center; fi ;;
image) grep -qx -- "$3" "$f/images" || exit 1
	case $* in
	*Labels*) cat "$f/schema.${3#sha256:}" 2>/dev/null || echo ;;
	*) printf '%s\n' "$3" ;;
	esac ;;
esac
EOF
cat >"$T/bin/curl" <<'EOF'
#!/usr/bin/env bash
f=$FAKE out=/dev/stdout url=''
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift 2 ;;
	--max-time|--max-filesize|--proto) shift 2 ;;
	-*) shift ;;
	*) url=$1; shift ;;
	esac
done
{ [ -f "$f/container" ] && [ ! -f "$f/stopped" ]; } || exit 7
read -r img src cid <"$f/container"
path=${url#http://127.0.0.1:18090}
[ "$path" = /readyz ] && exit 0
case $path in
/dl/amd64) n=speedtest-agent-linux-amd64 ;;
/dl/arm64) n=speedtest-agent-linux-arm64 ;;
/dl/unit) n=speedtest-agent.service ;;
/download/SHA256SUMS) n=SHA256SUMS ;;
*) exit 22 ;;
esac
gen=${src##*/}
if [ "$gen" = "${FAKE_SIGNAL_GEN:-}" ] && [ -f "$f/pid" ]; then kill -"${FAKE_SIGNAL:-TERM}" "$(cat "$f/pid")"; exit 0; fi
case " ${FAKE_BAD_GEN:-} " in *" $gen "*) printf 'tampered' >"$out"; exit 0 ;; esac
if [ "$n" = SHA256SUMS ] && [ "$gen" = "${FAKE_BAD_SUMS_GEN:-}" ]; then printf 'tampered' >"$out"; exit 0; fi
cat "$src/$n" >"$out"
EOF
chmod +x "$T/bin/docker" "$T/bin/curl"

names=(release.json SHA256SUMS speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service)
mkdist() { # NAME TAG -> $T/NAME/ (exactly the five files), $T/NAME.pins, $T/NAME.tar
	local d=$T/$1 n
	mkdir -p "$d"
	printf 'amd64 %s\n' "$2" >"$d/speedtest-agent-linux-amd64"
	printf 'arm64 %s\n' "$2" >"$d/speedtest-agent-linux-arm64"
	printf 'unit %s\n' "$2" >"$d/speedtest-agent.service"
	{
		for n in speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service; do (cd "$d" && sha256sum "$n"); done
		printf '%064d  speedtest-center-linux-amd64\n%064d  speedtest-migrate-linux-amd64\n' 1 2
	} >"$d/SHA256SUMS"
	python3 -I "$here/../../../scripts/release-manifest.py" "$d" 1.2.3 0123abc 2026-01-02T03:04:05Z
	(cd "$d" && sha256sum "${names[@]}" | LC_ALL=C sort -k2 >"$T/$1.pins" && tar -cf "$T/$1.tar" "${names[@]}")
}
genid() { LC_ALL=C sort "$1" | sha256sum | cut -d' ' -f1; }
IMG_A=sha256:$(printf '%064d' 0 | tr 0 a) IMG_B=sha256:$(printf '%064d' 0 | tr 0 b) IMG_C=sha256:$(printf '%064d' 0 | tr 0 c)
CID0=$(printf '%064d' 0 | tr 0 a) CID_E=$(printf '%064d' 0 | tr 0 e)
mkdist leg legacy; mkdist g1 one; mkdist g2 two
LID=$(genid "$T/leg.pins"); G1=$(genid "$T/g1.pins"); G2=$(genid "$T/g2.pins")

# ---- tar cut arithmetic: derived from member sizes, cross-checked against tar's own block numbers
member_off() { # NAME K: byte offset of member K's header
	local off=0 i=0 n sz
	for n in "${names[@]}"; do
		[ "$i" -lt "$2" ] || break
		sz=$(stat -c %s "$T/$1/$n"); off=$((off + 512 + (sz + 511) / 512 * 512)); i=$((i + 1))
	done
	printf '%s\n' "$off"
}
layout_ok() { # NAME: verify each header and the zero-block terminator
	local k=0 line b member found=false
	while IFS= read -r line; do
		[[ $line =~ ^block[[:space:]]+([0-9]+):[[:space:]](.*)$ ]] || return 1
		b=${BASH_REMATCH[1]} member=${BASH_REMATCH[2]}
		[ "$((b * 512))" -eq "$(member_off "$1" "$k")" ] || return 1
		if [ "$member" = '** Block of NULs **' ]; then
			found=true
			break
		fi
		[ "$k" -lt "${#names[@]}" ] && [ "$member" = "${names[$k]}" ] || return 1
		k=$((k + 1))
	done < <(LC_ALL=C tar --block-number -tf "$T/$1.tar")
	[ "$found" = true ] && [ "$k" -eq "${#names[@]}" ]
}
cut_boundary() { head -c "$(member_off "$1" "$2")" "$T/$1.tar" >"$3"; }
cut_inside() { local off sz; off=$(member_off "$1" "$2"); sz=$(stat -c %s "$T/$1/${names[$2]}"); head -c $((off + 512 + sz / 2)) "$T/$1.tar" >"$3"; }
cut_header() { head -c $(($(member_off "$1" "$2") + 100)) "$T/$1.tar" >"$3"; }
at_boundary() { local s; s=$(stat -c %s "$1"); [ "$s" -eq "$(member_off "$2" "$3")" ] && [ "$s" -lt "$(stat -c %s "$T/$2.tar")" ]; }
inside_data() { # FILE NAME K: strictly inside member K's data
	local off sz s; off=$(member_off "$2" "$3"); sz=$(stat -c %s "$T/$2/${names[$3]}"); s=$(stat -c %s "$1")
	[ "$s" -gt $((off + 512)) ] && [ "$s" -lt $((off + 512 + sz)) ]
}
inside_header() { local off s; off=$(member_off "$2" "$3"); s=$(stat -c %s "$1"); [ "$s" -gt "$off" ] && [ "$s" -lt $((off + 512)) ]; }

# ---- fixture state
wipe_root() { rm -rf -- "$FAKE"; [ ! -e "$ROOT" ] || wipe "$ROOT"; }
put_ctr() { rm -f "$FAKE/stopped"; printf '%s %s %s\n' "$1" "$2" "$3" >"$FAKE/container"; } # IMG SRC CID
reset() { # intact legacy directory (five files), container IMG_A running on it
	wipe_root
	mkdir -p "$ROOT/release" "$ROOT/state/in" "$FAKE"
	cp "$T"/leg/* "$ROOT/release/"
	printf '%s\n' "$IMG_A" "$IMG_B" "$IMG_C" >"$FAKE/images"
	put_ctr "$IMG_A" "$ROOT/release" "$CID0"
	schema "$IMG_A" "$M1"; schema "$IMG_B" "$M1"; schema "$IMG_C" "$M1"
}
M1=00001-$(printf '%064d' 1) M2="00001-$(printf '%064d' 1) 00002-$(printf '%064d' 2)"
schema() { printf '%s\n' "$2" >"$FAKE/schema.${1#sha256:}"; } # IMG TOKENS
other_bin() { printf '%064d  /usr/local/bin/speedtest-center\n%064d  /usr/local/bin/speedtest-migrate\n' 9 2 >"$FAKE/bin.${1#sha256:}"; }
ctr() { cat "$FAKE/container"; }
ctr_field() { cut -d' ' -f"$1" "$FAKE/container"; }
ctr_is() { # IMG GEN [CID_THAT_MUST_BE_GONE]
	[ "$(ctr_field 1)" = "$1" ] && [ "$(ctr_field 2)" = "$ROOT/releases/$2" ] && { [ -z "${3:-}" ] || [ "$(ctr_field 3)" != "$3" ]; }
}
pairs_fmt() { printf 'current %s %s\nprevious %s' "$1" "$2" "$3"; } # IMG GEN "none"|"IMG GEN"
pairs_are() { [ "$(cat "$ROOT/state/pairs" 2>/dev/null)" = "$1" ]; }
no_txn() { [ ! -e "$ROOT/state/txn" ]; }
pairs_unchanged_without_txn() { [ "$(cat "$ROOT/state/pairs")" = "$1" ] && no_txn; }
snap() { (cd "$ROOT/release" && { find . -type f -exec sha256sum {} + | LC_ALL=C sort; find . ! -type f -printf '%y %p\n' | LC_ALL=C sort; }); }
live() { { ctr 2>/dev/null || echo no-container; cat "$ROOT/state/pairs" 2>/dev/null || echo no-pairs; [ -e "$ROOT/state/txn" ] && echo txn || echo no-txn; snap; }; }
world() { { live; find -P "$ROOT/releases" "$ROOT/state/pins" -mindepth 1 -printf '%p %m %s\n' 2>/dev/null | LC_ALL=C sort; }; }
mk_txn() { printf 'phase switching\nfrom %s %s\nto %s %s\ncid %s\n' "$1" "$2" "$3" "$4" "$5" >"$ROOT/state/txn"; }
act() { # TAR PINS IMG; env (FAKE_*) comes from the caller; exec keeps BASHPID so signals hit the script
	local rid="1-$RANDOM"
	mkdir -p "$ROOT/state/in/$rid"
	cp "$1" "$ROOT/state/in/$rid/release.tar"
	cp "$2" "$ROOT/state/in/$rid/pins"
	( echo "$BASHPID" >"$FAKE/pid"; [ -z "${BLIND:-}" ] || exec 2>&7
		exec env --default-signal=PIPE bash "$T/bundle.sh" activate 18090 /dl/amd64 /dl/arm64 /dl/unit "$rid" "$3" ) 2>"$T/err"
}
other() { # VERB
	local rid="2-$RANDOM"
	mkdir -p "$ROOT/state/in/$rid"
	( echo "$BASHPID" >"$FAKE/pid"; [ -z "${BLIND:-}" ] || exec 2>&7
		exec env --default-signal=PIPE bash "$T/bundle.sh" "$1" 18090 /dl/amd64 /dl/arm64 /dl/unit "$rid" ) 2>"$T/err"
}
refused_untouched() { # PAT CMD...: must fail, say PAT on stderr, and leave world() identical
	local pat=$1 before; shift
	before=$(world)
	if "$@"; then return 1; fi
	grep -Eq -- "$pat" "$T/err" && [ "$before" = "$(world)" ]
}
legacy_refused() { # activation of g1 must refuse the legacy adoption with live state untouched
	local before; before=$(live)
	if act "$T/g1.tar" "$T/g1.pins" "$IMG_B"; then return 1; fi
	grep -q 'refusing legacy adoption' "$T/err" && [ "$before" = "$(live)" ] \
		&& [ -z "$(find "$ROOT/releases" -mindepth 1 -maxdepth 1 ! -name "$G1" -print -quit)" ]
}
stage_rejects() { # ARCHIVE strict|loose: stage must fail, print nothing; strict = nothing created
	local sp out
	sp=$(mktemp -d "$T/sp.XXXXXX") || return 1
	if out=$(stage_agent_generation "$sp" "$1" "$T/g1.pins" 2>"$T/err"); then return 1; fi
	[ -z "$out" ] && grep -q 'stage_agent_generation:' "$T/err" || return 1
	if [ "$2" = strict ]; then [ -z "$(find "$sp" -mindepth 1)" ]; else [ -z "$(find "$sp" -mindepth 1 ! -path "$sp/.agent-stage.*")" ]; fi
}
stage_ok() { # the full archive stages and the printed dir verifies; nothing is hidden by redirection
	local sp out
	sp=$(mktemp -d "$T/sp.XXXXXX") || return 1
	out=$(stage_agent_generation "$sp" "$T/g1.tar" "$T/g1.pins") || return 1
	[ -d "$out" ] && [ "$(dirname "$out")" = "$sp" ] && verify_agent_generation "$out" "$T/g1.pins"
}
same_bytes() { local n; for n in "${names[@]}"; do cmp -s -- "$1/$n" "$2/$n" || return 1; done; }
tamper() { local f=$ROOT/releases/$1/$2 m; m=$(stat -c %a "$f"); cp -p "$f" "$T/bak"; echo "$m" >"$T/bakm"; chmod u+w "$f"; printf x >>"$f"; chmod "$m" "$f"; }
untamper() { local f=$ROOT/releases/$1/$2; chmod u+w "$f"; cat "$T/bak" >"$f"; chmod "$(cat "$T/bakm")" "$f"; }

{ printf '#!/usr/bin/env bash\n'; cat "$lib/verify-agent-generation.sh" "$lib/stage-agent-generation.sh" "$lib/release-activate.sh"; } >"$T/bundle.sh"
# shellcheck disable=SC1091
. "$lib/verify-agent-generation.sh"
# shellcheck disable=SC1091
. "$lib/stage-agent-generation.sh"

# ===== 1. staging directly (24)
t "derived member offsets equal tar's block numbers" layout_ok g1
for k in 0 1 2 3 4; do
	cut_boundary g1 "$k" "$T/cut.tar"
	t "stage cut $k: file ends exactly after $k whole members" at_boundary "$T/cut.tar" g1 "$k"
	t "stage cut $k: rejected, nothing created" stage_rejects "$T/cut.tar" strict
done
for k in 0 1 2 3 4; do
	cut_inside g1 "$k" "$T/cut.tar"
	t "stage inside member $k: size is strictly inside its data" inside_data "$T/cut.tar" g1 "$k"
	t "stage inside member $k: rejected, no staged dir accepted" stage_rejects "$T/cut.tar" loose
done
cut_header g1 4 "$T/cut.tar"
t "stage header cut: size is inside member 4's header" inside_header "$T/cut.tar" g1 4
t "stage header cut: rejected" stage_rejects "$T/cut.tar" loose
t "stage accepts the full archive and the printed dir verifies" stage_ok

# ===== 2. activation with an interrupted transfer (7)
reset
for k in 0 1 2 3 4; do
	cut_boundary g1 "$k" "$T/cut.tar"
	t "activate cut $k: refused, container/pairs/txn/releases/pins/legacy untouched" \
		refused_untouched 'stage_agent_generation:' act "$T/cut.tar" "$T/g1.pins" "$IMG_B"
done
cut_inside g1 4 "$T/cut.tar"
t "activate inside the last member: refused, nothing left behind" \
	refused_untouched 'stage_agent_generation:' act "$T/cut.tar" "$T/g1.pins" "$IMG_B"
cut_header g1 4 "$T/cut.tar"
t "activate mid-header of the last member: refused, nothing left behind" \
	refused_untouched 'stage_agent_generation:' act "$T/cut.tar" "$T/g1.pins" "$IMG_B"

# ===== 2b. an altered or missing agent file in the candidate archive is refused (9)
mk_bad() { # MEMBER altered|missing: $T/bad.tar, and $T/bad.pins taken from its bytes as prod.sh pins what it ships
	rm -rf -- "$T/bad" && cp -r "$T/g1" "$T/bad" || return 1
	if [ "$2" = altered ]; then printf x >>"$T/bad/$1"; else rm -f -- "$T/bad/$1"; fi
	(cd "$T/bad" && tar -cf "$T/bad.tar" -- * && sha256sum -- * | LC_ALL=C sort -k2 >"$T/bad.pins")
}
reset
for n in speedtest-agent.service speedtest-agent-linux-amd64 speedtest-agent-linux-arm64; do
	mk_bad "$n" altered
	t "candidate $n altered after pinning: refused, nothing live changed" \
		refused_untouched "stage_agent_generation: digest mismatch: $n" act "$T/bad.tar" "$T/g1.pins" "$IMG_B"
	t "candidate $n altered before pinning: refused, nothing live changed" \
		refused_untouched "SHA256SUMS digest mismatch: $n" act "$T/bad.tar" "$T/bad.pins" "$IMG_B"
	mk_bad "$n" missing
	t "candidate $n missing: refused, nothing live changed" \
		refused_untouched 'exactly the five members' act "$T/bad.tar" "$T/bad.pins" "$IMG_B"
done

# ===== 3. damaged or unverifiable legacy adoption is refused before the container is touched (11)
mut_two_files() { rm -f "$ROOT/release/SHA256SUMS" "$ROOT/release/speedtest-agent-linux-amd64" "$ROOT/release/speedtest-agent-linux-arm64"; }
mut_no_arm64() { rm -f "$ROOT/release/speedtest-agent-linux-arm64"; }
mut_unit() { printf x >>"$ROOT/release/speedtest-agent.service"; }
mut_amd64() { printf x >>"$ROOT/release/speedtest-agent-linux-amd64"; }
mut_arm64() { printf x >>"$ROOT/release/speedtest-agent-linux-arm64"; }
mut_sums() { printf 'x\n' >>"$ROOT/release/SHA256SUMS"; }
mut_extra() { printf x >"$ROOT/release/secret.txt"; }
mut_symlink() { rm -f "$ROOT/release/speedtest-agent.service"; ln -s release.json "$ROOT/release/speedtest-agent.service"; }
for m in two_files no_arm64 unit amd64 arm64 sums extra symlink; do
	reset; "mut_$m"
	t "legacy refused: $m" legacy_refused
done
reset
served_differs() { FAKE_BAD_GEN=release legacy_refused; }
t "legacy refused: intact dir but served bytes differ" served_differs
reset; mkdir -p "$T/elsewhere"; put_ctr "$IMG_A" "$T/elsewhere" "$CID0"
t "legacy refused: mount is not the legacy directory" legacy_refused
reset; put_ctr 'speedtest-center:latest' "$ROOT/release" "$CID0"
t "legacy refused: running image is a tag, not an exact ID" legacy_refused

# ===== 4. initial migration of an intact legacy pair (12)
reset; before=$(snap)
t "intact legacy: first activation succeeds" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "container runs the exact candidate pair" ctr_is "$IMG_B" "$G1"
t "container is a newly started one" test "$(ctr_field 3)" != "$CID0"
t "pairs: current candidate, previous the imported legacy generation" pairs_are "$(pairs_fmt "$IMG_B" "$G1" "$IMG_A $LID")"
t "imported generation holds exactly five files" test "$(find "$ROOT/releases/$LID" -mindepth 1 -maxdepth 1 -printf . | wc -c)" -eq 5
t "imported generation verifies against its retained pins" verify_agent_generation "$ROOT/releases/$LID" "$ROOT/state/pins/$LID"
t "imported generation bytes equal the legacy bytes" same_bytes "$ROOT/releases/$LID" "$T/leg"
t "retained pins hash to the generation ID" test "$(LC_ALL=C sort "$ROOT/state/pins/$LID" | sha256sum | cut -d' ' -f1)" = "$LID"
t "legacy directory untouched" test "$(snap)" = "$before"
t "no txn after commit" no_txn
reset; rm -f "$FAKE/container"
t "fresh install (nothing running): activation succeeds" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "fresh install: previous is none" pairs_are "$(pairs_fmt "$IMG_B" "$G1" none)"

# ===== 5. failed first activation restores and proves the imported pair (14)
reset; before=$(snap)
FAKE_BAD_GEN="$G1" t "bad candidate bytes: first activation fails" inv act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "imported pair restored on a new container" ctr_is "$IMG_A" "$LID" "$CID0"
t "restored pair is recorded: current imported, previous none" pairs_are "$(pairs_fmt "$IMG_A" "$LID" none)"
t "no txn left" no_txn
t "legacy directory untouched" test "$(snap)" = "$before"
t "restored generation verifies against retained pins" verify_agent_generation "$ROOT/releases/$LID" "$ROOT/state/pins/$LID"
reset
FAKE_BAD_GEN="$G1 $LID" t "candidate and imported pair both serve wrong bytes: activation fails" inv act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "unprovable restore keeps the txn" test -e "$ROOT/state/txn"
t "unprovable restore does not record pairs" test ! -e "$ROOT/state/pairs"
FAKE_BAD_GEN="$LID" t "recover refuses while served bytes are wrong (readyz alone is not enough)" inv other recover
t "recover succeeds once the bytes are right" other recover
t "recovered container is the imported pair" ctr_is "$IMG_A" "$LID"
t "recovery committed the imported pair" pairs_are "$(pairs_fmt "$IMG_A" "$LID" none)"
t "txn cleared" no_txn

# ===== 6. validation failures, signals (15)
reset
t "base: first activation succeeds" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
pairs=$(cat "$ROOT/state/pairs"); c1=$(ctr_field 3)
FAKE_BAD_GEN="$G2" t "bad download: activation fails" inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "bad download: previous pair restored on a new container" ctr_is "$IMG_B" "$G1" "$c1"
t "bad download: pairs unchanged" test "$(cat "$ROOT/state/pairs")" = "$pairs"
t "bad download: no txn" no_txn
c1=$(ctr_field 3)
FAKE_BAD_SUMS_GEN="$G2" t "wrong served checksum list: activation fails" inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "wrong checksum list: previous pair restored with correct served checksums" ctr_is "$IMG_B" "$G1" "$c1"
t "wrong checksum list: pairs unchanged and txn cleared" pairs_unchanged_without_txn "$pairs"
c1=$(ctr_field 3)
FAKE_SIGNAL_GEN="$G2" FAKE_SIGNAL=TERM t "SIGTERM during validation: run fails" inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "SIGTERM: previous pair restored on a new container" ctr_is "$IMG_B" "$G1" "$c1"
t "SIGTERM: pairs unchanged and no txn" pairs_unchanged_without_txn "$pairs"
FAKE_SIGNAL_GEN=$G2 FAKE_SIGNAL=KILL act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
sleep 0.3
t "SIGKILL left a txn and the candidate running" test -e "$ROOT/state/txn"
t "txn recorded the candidate's container ID" grep -qx "cid $(ctr_field 3)" "$ROOT/state/txn"
ck=$(ctr_field 3)
t "recover settles it" other recover
t "recover restored the previous pair on a new container" ctr_is "$IMG_B" "$G1" "$ck"
t "recover cleared the txn" no_txn
t "second activation succeeds" act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "pairs: current second, previous first" pairs_are "$(pairs_fmt "$IMG_C" "$G2" "$IMG_B $G1")"

# ===== 7. txn committed before the interruption: the real container decides (15)
mk_txn "$IMG_B" "$G1" "$IMG_C" "$G2" "$(ctr_field 3)"; before=$(ctr)
t "committed, container matches: recover ok" other recover
t "committed, container matches: same container kept" test "$(ctr)" = "$before"
t "committed, container matches: txn cleared" no_txn
mk_txn "$IMG_B" "$G1" "$IMG_C" "$G2" "$CID_E"; c=$(ctr_field 3)
t "committed, container ID differs from the txn: recover ok" other recover
t "committed, container ID differs: rebuilt as the committed pair" ctr_is "$IMG_C" "$G2" "$c"
t "committed, container ID differs: txn cleared" no_txn
put_ctr "$IMG_C" "$ROOT/releases/$G1" "$CID_E"; mk_txn "$IMG_B" "$G1" "$IMG_C" "$G2" "$CID_E"
t "committed, wrong mount: recover ok" other recover
t "committed, wrong mount: rebuilt on the committed generation" ctr_is "$IMG_C" "$G2" "$CID_E"
t "committed, wrong mount: txn cleared" no_txn
put_ctr "$IMG_B" "$ROOT/releases/$G2" "$CID_E"; mk_txn "$IMG_B" "$G1" "$IMG_C" "$G2" "$CID_E"
t "committed, wrong image: recover ok" other recover
t "committed, wrong image: rebuilt with the committed image" ctr_is "$IMG_C" "$G2" "$CID_E"
t "committed, wrong image: txn cleared" no_txn
mk_txn "$IMG_B" "$G1" "$IMG_C" "$G2" "$(ctr_field 3)"
FAKE_BAD_GEN="$G2" t "committed, right container but wrong served bytes: recover fails" inv other recover
t "committed, wrong served bytes: txn kept" test -e "$ROOT/state/txn"
t "committed, once bytes are right: recover ok" other recover

# ===== 8. rollback verifies immutable ID and full inventory; strict activate; lock (12)
tamper "$G1" speedtest-agent-linux-amd64
t "rollback refused: previous binary altered, world untouched" refused_untouched 'verify_agent_generation:|release: ' other rollback
untamper "$G1" speedtest-agent-linux-amd64
chmod u+w "$ROOT/releases/$G1"; printf x >"$ROOT/releases/$G1/extra"; chmod 0555 "$ROOT/releases/$G1"
t "rollback refused: extra file in the previous generation" refused_untouched 'verify_agent_generation:|release: ' other rollback
chmod u+w "$ROOT/releases/$G1"; rm -f "$ROOT/releases/$G1/extra"; chmod 0555 "$ROOT/releases/$G1"
mv "$ROOT/state/pins/$G1" "$T/pins.bak"
t "rollback refused: retained pins missing" refused_untouched 'no retained pins' other rollback
mv "$T/pins.bak" "$ROOT/state/pins/$G1"
cp -p "$ROOT/state/pins/$G1" "$T/pins.bak"; chmod u+w "$ROOT/state/pins/$G1"; echo junk >>"$ROOT/state/pins/$G1"
t "rollback refused: retained pins no longer hash to the ID" refused_untouched 'do not match generation ID' other rollback
cat "$T/pins.bak" >"$ROOT/state/pins/$G1"; chmod 0444 "$ROOT/state/pins/$G1"
c=$(ctr_field 3)
t "rollback succeeds on intact generation" other rollback
t "rollback runs the previous pair on a new container" ctr_is "$IMG_B" "$G1" "$c"
t "rollback pairs swapped" pairs_are "$(pairs_fmt "$IMG_B" "$G1" "$IMG_C $G2")"
rm -f "$FAKE/container"
t "rollback with an unproven current succeeds" other rollback
t "unproven current is not recorded as a rollback target" pairs_are "$(pairs_fmt "$IMG_C" "$G2" none)"
t "rolled-back container is the previous pair" ctr_is "$IMG_C" "$G2"
strict_activate() { FAKE_BAD_GEN=$G2 refused_untouched 'not proven' act "$T/g1.tar" "$T/g1.pins" "$IMG_B"; }
t "activate refused before any change when the current pair is not proven" strict_activate
( exec 9>"$ROOT/state/lock"; flock 9; sleep 3 ) &
holder=$!
sleep 0.3
t "parallel operation refused, world untouched" refused_untouched 'holds the lock' act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
kill "$holder" 2>/dev/null; wait "$holder" 2>/dev/null

# ===== 9. fresh bootstrap with real Docker's lowercase not-found: absence is proven by an exact listing (12)
lower_diag() { local e; e=$(docker inspect speedtest-center 2>&1 >/dev/null) && return 1; [ "$e" = 'error: no such object: speedtest-center' ]; }
err_has() { grep -q -- "$1" "$T/err"; }
reset; rm -f "$FAKE/container"
t "fake docker emits the lowercase not-found diagnostic" lower_diag
t "lowercase not-found + empty exact listing: first activation succeeds" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "absence was confirmed through the container listing" test -s "$FAKE/ps.log"
t "lowercase fresh install: container runs the candidate pair" ctr_is "$IMG_B" "$G1"
t "lowercase fresh install: previous is none" pairs_are "$(pairs_fmt "$IMG_B" "$G1" none)"
t "lowercase fresh install: no txn" no_txn
reset; rm -f "$FAKE/container"
FAKE_PS_FAIL=1 t "listing failure after failed inspect is not absence" legacy_refused
reset; rm -f "$FAKE/container"
FAKE_PS_OUT=garbage t "malformed listing is not absence" legacy_refused
reset; rm -f "$FAKE/container"
FAKE_PS_OUT=speedtest-center-old t "non-exact listed name is not absence" legacy_refused
reset
FAKE_INSPECT_FAIL=1 t "exact present container after failed inspect is refused untouched" legacy_refused
t "present-but-uninspectable refusal says so" err_has 'exists but cannot be inspected'
FAKE_INSPECT_FAIL=1 FAKE_PS_FAIL=1 t "failed inspect and failed listing on a present container is refused" legacy_refused

# ===== 10. one port range: decimal 1..65535
port_ok() { (
	# shellcheck source=/dev/null
	. "$T/bundle.sh"; rel_conf "$1" /dl/amd64 /dl/arm64 /dl/unit
); }
for port in 1 9 10 18090 65535; do t "port $port accepted" port_ok "$port"; done
for port in 0 00 09 65536 100000 -1 abc ''; do t "port '$port' rejected" inv port_ok "$port"; done

# ===== 11. automatic restore needs a proven schema
running() { [ ! -f "$FAKE/stopped" ]; }
served_by_current() { ( # GEN: the running container passes the served-bytes proof for GEN
	# shellcheck source=/dev/null
	. "$T/bundle.sh"; rel_conf 18090 /dl/amd64 /dl/arm64 /dl/unit && rel_served_ok "$ROOT/releases/$1"
); }
held() { # IMG GEN: the unproven attempted pair is stopped, not replaced; journal kept, operator told why
	ctr_is "$1" "$2" && ! running && [ -e "$ROOT/state/txn" ] && grep -q 'schema compatibility is not proven' "$T/err"
}
reset
t "schema: base activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
pairs=$(cat "$ROOT/state/pairs"); schema "$IMG_C" "$M2"
FAKE_BAD_GEN="$G2" t "schema: candidate with a new migration fails after start" inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "schema: previous image is not started; journal kept" held "$IMG_C" "$G2"
t "schema: pairs unchanged while held" test "$(cat "$ROOT/state/pairs")" = "$pairs"
t "schema: plain recover keeps holding" inv other recover
t "schema: still the attempted pair" held "$IMG_C" "$G2"
t "schema: a new activation is blocked while held" inv act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "schema: operator-verified recover restores the previous pair" other recover-schema-verified
t "schema: previous pair runs" ctr_is "$IMG_B" "$G1"
t "schema: journal cleared, pairs unchanged" pairs_unchanged_without_txn "$pairs"
reset; rm -f -- "$FAKE/schema.${IMG_A#sha256:}"; before=$(snap) # as in production: built without the label
FAKE_BAD_GEN="$G1" t "schema: previous image without the label, activation fails" inv act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "schema: unlabelled previous image is held, not started" held "$IMG_B" "$G1"
t "schema: nothing is recorded as current" test ! -e "$ROOT/state/pairs"
t "first cutover: plain recover keeps holding" inv other recover
t "first cutover: the candidate stays stopped" held "$IMG_B" "$G1"
t "first cutover: attested recover succeeds with no pairs recorded" other recover-schema-verified
t "first cutover: the legacy image runs on the imported generation" ctr_is "$IMG_A" "$LID"
t "first cutover: it is running" running
t "first cutover: it is recorded as current" pairs_are "$(pairs_fmt "$IMG_A" "$LID" none)"
t "first cutover: journal cleared" no_txn
t "first cutover: legacy directory untouched" test "$(snap)" = "$before"
reset
t "schema: base for rollback" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
schema "$IMG_C" "$M2"
t "schema: activation with a new migration succeeds" act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "schema: rollback to fewer migrations is refused untouched" refused_untouched 'schema compatibility is not proven' other rollback
FAKE_BAD_GEN="$G1" t "schema: failed attested rollback fails" inv other rollback-schema-verified
t "schema: the newer pair is restored automatically" ctr_is "$IMG_C" "$G2"
t "schema: no journal after that restore" no_txn

# ===== 12. interrupted rollback from a corrupt current pair
reset
t "rollback: first activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "rollback: second activation" act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
tamper "$G2" speedtest-agent-linux-amd64
FAKE_SIGNAL_GEN=$G1 FAKE_SIGNAL=KILL other rollback
sleep 0.3
t "rollback: killed before the pair commit" test -e "$ROOT/state/txn"
t "rollback: recover finishes it without the corrupt pair" other recover
t "rollback: previous pair runs" ctr_is "$IMG_B" "$G1"
t "rollback: previous pair recorded, corrupt one dropped" pairs_are "$(pairs_fmt "$IMG_B" "$G1" none)"
t "rollback: journal cleared" no_txn

# ===== 13. image and bundle must come from one build
reset; other_bin "$IMG_A"
t "build: legacy image with a different center binary is refused" legacy_refused
t "build: the refusal names the mismatch" err_has 'not the same build'
reset; other_bin "$IMG_B"; before=$(live)
t "build: candidate image not matching its bundle is refused" inv act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "build: nothing live changed" test "$before" = "$(live)"

# ===== 14. no command starts an older image without proof
newer_current() { # current = IMG_C/G2 with one more migration, previous = IMG_B/G1
	reset
	act "$T/g1.tar" "$T/g1.pins" "$IMG_B" && schema "$IMG_C" "$M2" && act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
}
refusal='schema compatibility is not proven'
t "gate: newer current set up" newer_current
t "gate: rollback over a new migration is refused untouched" refused_untouched "$refusal" other rollback
t "gate: the refusal names the attested command" err_has 'rollback --schema-verified'
t "gate: attested rollback succeeds" other rollback-schema-verified
t "gate: previous pair runs" ctr_is "$IMG_B" "$G1"
t "gate: rollback forward to the covering image needs no attestation" other rollback
t "gate: newer pair runs again" ctr_is "$IMG_C" "$G2"
: >"$FAKE/schema.${IMG_B#sha256:}"
t "gate: rollback to an unlabelled image is refused untouched" refused_untouched "$refusal" other rollback
t "gate: attested rollback to an unlabelled image succeeds" other rollback-schema-verified
reset
t "gate: base activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
schema "$IMG_B" "$M2"
older_refused() { local before; before=$(live); inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C" && err_has "$refusal" && [ "$before" = "$(live)" ]; }
t "gate: deploying an image with fewer migrations is refused" older_refused
: >"$FAKE/schema.${IMG_C#sha256:}"
t "gate: deploying an unlabelled image over a labelled one is refused" older_refused

t "gate: newer current for interrupted rollback" newer_current
tamper "$G2" speedtest-agent-linux-amd64
FAKE_SIGNAL_GEN=$G1 FAKE_SIGNAL=KILL other rollback-schema-verified
sleep 0.3
t "gate: attested rollback from a corrupt current left a journal" test -e "$ROOT/state/txn"
t "gate: plain recover does not finish it" inv other recover
t "gate: recover says why" err_has "$refusal"
t "gate: the proven older candidate stays available" running
t "gate: journal kept" test -e "$ROOT/state/txn"
FAKE_BAD_GEN=$G1 t "gate: plain recover with bad served bytes fails" inv other recover
t "gate: the unproven candidate is stopped" inv running
t "gate: attested recover finishes the rollback" other recover-schema-verified
t "gate: previous pair runs and serves" ctr_is "$IMG_B" "$G1"
t "gate: previous pair recorded" pairs_are "$(pairs_fmt "$IMG_B" "$G1" none)"

# ===== 15. a held or failed switch leaves no unproven container running
reset
t "hold: base activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
schema "$IMG_C" "$M2"
FAKE_BAD_GEN=$G2 t "hold: invalid served candidate fails" inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "hold: it cannot remain running" inv running
t "hold: journal kept" test -e "$ROOT/state/txn"
reset
t "hold: base for a proven candidate" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
schema "$IMG_C" "$M2"
FAKE_SIGNAL_GEN=$G2 FAKE_SIGNAL=KILL act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
sleep 0.3
t "hold: recover keeps the journal" inv other recover
t "hold: a proven candidate stays running" running
t "hold: it is the candidate" ctr_is "$IMG_C" "$G2"
reset
t "hold: base for an untouched previous container" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
schema "$IMG_C" "$M2"
FAKE_BAD_GEN=$G2 act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
put_ctr "$IMG_B" "$ROOT/releases/$G1" "$CID_E"; mk_txn "$IMG_B" "$G1" "$IMG_C" "$G2" none
t "hold: the older container serves its own bundle" served_by_current "$G1"
t "hold: recover with the older image running fails" inv other recover
t "hold: matching bytes are not schema proof; it is stopped" inv running
t "hold: the older image and journal are kept for the operator" held "$IMG_B" "$G1"
t "hold: attested recover starts it again" other recover-schema-verified
t "hold: it runs" running
FAKE_BAD_GEN=$G2 act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
put_ctr "$IMG_C" "$ROOT/releases/$G2" "$CID_E"
FAKE_BAD_GEN=$G2 FAKE_STOP_FAIL=1 t "hold: a failed stop is reported" inv other recover
t "hold: the report is explicit" err_has 'could not be stopped'
reset
FAKE_BAD_GEN="$G1 $LID" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "restore: a restore that serves wrong bytes is not left running" inv running

# ===== 16. a labelled current image's migrations must be in the candidate unchanged
M1_EDITED=00001-$(printf '%064d' 7)
altered_refused() { # TOKENS: candidate IMG_C with TOKENS over current IMG_B: nothing live changes
	local before; before=$(live)
	schema "$IMG_C" "$1"
	inv act "$T/g2.tar" "$T/g2.pins" "$IMG_C" && err_has 'schema compatibility is not proven' && [ "$before" = "$(live)" ]
}
reset
t "hash: base activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
t "hash: same version with altered content is refused" altered_refused "$M1_EDITED"
t "hash: altered content plus an addition is refused" altered_refused "$M1_EDITED 00002-$(printf '%064d' 2)"
schema "$IMG_C" "$M2"
t "hash: unchanged migrations plus an addition are accepted" act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
reset; : >"$FAKE/schema.${IMG_A#sha256:}"; schema "$IMG_B" "$M1_EDITED"
t "hash: first cutover over an unlabelled legacy image is not gated" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"

# ===== 17. interrupted before the old container was removed: the same container ID proves nothing else ran
interrupted_before_rm() { # IMG: activate g2 (legacy: g1) as IMG and kill the helper at the removal
	schema "$1" "$M2"
	FAKE_KILL_RM=1 act "$2" "$3" "$1"
	sleep 0.3
}
journal_has() { grep -qx -- "$1" "$ROOT/state/txn"; }
normal_cut() { reset; act "$T/g1.tar" "$T/g1.pins" "$IMG_B" && { interrupted_before_rm "$IMG_C" "$T/g2.tar" "$T/g2.pins"; test -e "$ROOT/state/txn"; }; }
t "untouched: normal pair interrupted before removal" normal_cut
orig=$(ctr_field 3) pairs=$(cat "$ROOT/state/pairs")
t "untouched: journal holds the original container ID" journal_has "orig $orig"
t "untouched: plain recover succeeds" other recover
t "untouched: the same container still runs" ctr_is "$IMG_B" "$G1"
t "untouched: it was not replaced or stopped" test "$(ctr_field 3) $(running && echo up)" = "$orig up"
t "untouched: pairs unchanged and journal cleared" pairs_unchanged_without_txn "$pairs"

reset
interrupted_before_rm "$IMG_B" "$T/g1.tar" "$T/g1.pins"
t "untouched legacy: interrupted first cutover left a journal" journal_has "orig $CID0"
t "untouched legacy: plain recover succeeds" other recover
t "untouched legacy: the original container runs on its own mount" test "$(ctr)" = "$IMG_A $ROOT/release $CID0"
t "untouched legacy: it was not stopped" running
t "untouched legacy: journal cleared" no_txn
t "untouched legacy: no pair is recorded for the legacy mount" test ! -e "$ROOT/state/pairs"
schema "$IMG_B" "$M1"
t "untouched legacy: the next activation adopts it and succeeds" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"

# ===== 18. anything less than the untouched proof stays held
not_untouched() { # recover must fail and leave the older image stopped with its journal
	if other recover; then return 1; fi
	err_has 'schema compatibility is not proven' && [ -e "$ROOT/state/txn" ] && ! running
}
normal_cut >/dev/null; orig=$(ctr_field 3)
put_ctr "$IMG_B" "$ROOT/releases/$G1" "$CID_E"
t "held: the same image under a new ID is not the original" not_untouched
normal_cut >/dev/null; put_ctr "$IMG_C" "$ROOT/releases/$G1" "$(ctr_field 3)"
t "held: the original ID with another image is not the source" not_untouched
normal_cut >/dev/null
FAKE_BAD_GEN=$G1 t "held: the original container serving altered bytes" not_untouched
normal_cut >/dev/null; : >"$FAKE/stopped"
t "held: the original container not running" not_untouched
normal_cut >/dev/null; sed -i 's/^orig .*/orig none/' "$ROOT/state/txn"
t "held: an unreadable original ID proves nothing" not_untouched
normal_cut >/dev/null; sed -i '/^orig /d' "$ROOT/state/txn"
t "held: a journal without the field proves nothing" not_untouched
t "held: the operator override still restores" other recover-schema-verified
t "held: the previous pair runs again" ctr_is "$IMG_B" "$G1"
normal_cut >/dev/null
FAKE_INSPECT_FAIL=1 t "held: an uninspectable container keeps the journal" inv other recover
t "held: journal kept" test -e "$ROOT/state/txn"

reset
t "replaced: base activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
schema "$IMG_C" "$M2"
FAKE_SIGNAL_GEN=$G2 FAKE_SIGNAL=KILL act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
sleep 0.3
FAKE_BAD_GEN=$G2 t "replaced: candidate with altered bytes is held" inv other recover
t "replaced: it is stopped and not replaced" held "$IMG_C" "$G2"
t "replaced: the operator override restores" other recover-schema-verified

# ===== 19. a journal that is not exactly understood changes nothing
normal_cut >/dev/null
cp "$ROOT/state/txn" "$T/txn.good"
bad_journal() { # SED_SCRIPT
	sed "$1" "$T/txn.good" >"$ROOT/state/txn"
	refused_untouched 'txn' other recover
}
for edit in 's/^orig .*/orig abc/' 's/^orig .*/& extra/' 's/^phase .*/phase done/' 's/^cid .*/cid/' \
	'/^cid /d' '/^from /d' '/^phase /d' "\$a orig none" "\$a colour red" 's/^from .*/from none x/'; do
	t "journal refused: $edit" bad_journal "$edit"
done

# ===== 20. a lost log reader (dropped SSH session) must not stop settlement (12)
rm -f -- "$T/pipe"; mkfifo "$T/pipe"
exec 8<>"$T/pipe" # lets the next open return without a reader
exec 7>"$T/pipe"
exec 8<&- # fd 7 is now a write end with no reader
exits_with() { local want=$1; shift; "$@"; [ "$?" -eq "$want" ]; }
pipe_is_broken() { exits_with 141 env --default-signal=PIPE bash -c 'echo x >&2' 2>&7; }
t "log lost: an unprotected shell is killed by this pipe" pipe_is_broken
reset
t "log lost: base activation" act "$T/g1.tar" "$T/g1.pins" "$IMG_B"
pairs=$(cat "$ROOT/state/pairs"); c1=$(ctr_field 3)
BLIND=1 FAKE_BAD_GEN=$G2 t "log lost: bad candidate fails without dying on the pipe" exits_with 1 act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
t "log lost: the previous pair is restored" ctr_is "$IMG_B" "$G1" "$c1"
t "log lost: pairs unchanged and journal cleared" pairs_unchanged_without_txn "$pairs"
schema "$IMG_C" "$M2"
BLIND=1 FAKE_BAD_GEN=$G2 t "log lost: unproven schema also fails without dying" exits_with 1 act "$T/g2.tar" "$T/g2.pins" "$IMG_C"
stopped_with_txn() { ctr_is "$IMG_C" "$G2" && ! running && [ -e "$ROOT/state/txn" ]; }
t "log lost: the wrong candidate is stopped and the journal kept" stopped_with_txn
BLIND=1 t "log lost: plain recover still holds" exits_with 1 other recover
BLIND=1 t "log lost: attested recover succeeds" other recover-schema-verified
t "log lost: the previous pair runs" ctr_is "$IMG_B" "$G1"
t "log lost: recovered state is complete" pairs_unchanged_without_txn "$pairs"
BLIND=1 t "log lost: a successful recover still reports success" other recover
exec 7>&-

echo "SUMMARY $PASS ok, $FAILN FAIL (plan $PLAN)"
[ "$FAILN" -eq 0 ] && [ "$((PASS + FAILN))" -eq "$PLAN" ]
