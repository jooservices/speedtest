#!/bin/sh
# scripts/test-install-ac3.sh
# JOOST-263 AC3: runs the real internal/center/install/install.sh against a mock curl
# that serves only exact fixture URLs from on-disk "generations". It opens no sockets
# and makes no network, Docker, SSH or production calls, and measures no speed.
# Stable old/new/rollback installs, then mixed-generation reads (agent or unit from old,
# everything else from new) that must be rejected before enrollment, then one retry
# against a single complete generation.
set -eu

here="$(CDPATH='' cd -- "$(dirname -- "$0")/../../.." && pwd)"
script="$here/internal/center/install/install.sh"
mkdir -p "$here/.tmp"
work="$(mktemp -d "$here/.tmp/install-ac3.XXXXXX")"
trap 'rm -rf "$work"' EXIT

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

center="http://127.0.0.1:18263"
libre_url="http://127.0.0.1:18264/librespeed"
token="fixture-token-ac3-synthetic"
gens="$work/gens"
bin="$work/bin"
root="$work/root"
plan="$work/plan"
counter="$work/token-counter"
requests="$work/requests"
side="$work/side-effects"
denied="$work/denied"
log="$work/install.log"
mkdir -p "$gens" "$bin"
: >"$denied"

# Mock curl: exact loopback fixture URLs only, files copied from the generation the plan names.
cat >"$bin/curl" <<'EOF'
#!/bin/sh
out=""
url=""
while [ $# -gt 0 ]; do
	case "$1" in
	-o) out="$2"; shift 2 ;;
	--max-time) shift 2 ;;
	-*) shift ;;
	*) url="$1"; shift ;;
	esac
done
case "$url" in
"$FIXTURE_CENTER/download/speedtest-agent-linux-amd64" | \
"$FIXTURE_CENTER/download/speedtest-agent-linux-arm64" | \
"$FIXTURE_CENTER/download/SHA256SUMS" | \
"$FIXTURE_CENTER/download/speedtest-agent.service" | \
"$FIXTURE_LIBRE/librespeed-cli_1.0.14_linux_amd64.tar.gz" | \
"$FIXTURE_LIBRE/librespeed-cli_1.0.14_linux_arm64.tar.gz" | \
"$FIXTURE_LIBRE/checksums.txt") ;;
*)
	printf '%s\n' "$url" >>"$FIXTURE_DENIED"
	exit 7
	;;
esac
[ -n "$out" ] || exit 2
name="${url##*/}"
gen="$(awk -v n="$name" '$1 == n { g = $2 } $1 == "*" { d = $2 } END { if (g != "") print g; else print d }' "$FIXTURE_PLAN")"
[ -n "$gen" ] && [ -f "$FIXTURE_GENS/$gen/$name" ] || exit 22
printf '%s %s\n' "$name" "$gen" >>"$FIXTURE_REQUESTS"
cp "$FIXTURE_GENS/$gen/$name" "$out"
EOF
chmod 0755 "$bin/curl"

# Shims that record any attempt at user creation or systemd use (must stay empty).
cat >"$bin/side-effect" <<'EOF'
#!/bin/sh
printf '%s\n' "${0##*/}" >>"$FIXTURE_SIDE_LOG"
exit 0
EOF
chmod 0755 "$bin/side-effect"
for shim in systemctl useradd runuser chown; do
	cp "$bin/side-effect" "$bin/$shim"
done
rm -f "$bin/side-effect"

# Fake agent body: counts one enrollment per call and never prints or stores the token.
cat >"$work/agent-body" <<'EOF'
[ "${1:-}" = enroll ] || exit 2
if [ "${5:-}" = "$FIXTURE_TOKEN" ]; then
	printf 'enroll\n' >>"$FIXTURE_TOKEN_COUNTER"
else
	printf 'unexpected\n' >>"$FIXTURE_TOKEN_COUNTER"
fi
printf 'fixture-credential\n' >"$SPEEDTEST_AGENT_CREDENTIAL"
EOF

build_gen() { # generation
	g="$gens/$1"
	mkdir -p "$g"
	for a in amd64 arm64; do
		{
			printf '#!/bin/sh\n# fixture agent generation=%s arch=%s\n' "$1" "$a"
			cat "$work/agent-body"
		} >"$g/speedtest-agent-linux-$a"
		stage="$work/stage-$1-$a"
		mkdir -p "$stage"
		printf '#!/bin/sh\n# fixture librespeed generation=%s arch=%s\n[ "$*" = "--version" ] || exit 2\necho "librespeed-cli v1.0.14 (fixture)"\n' "$1" "$a" >"$stage/librespeed-cli"
		chmod 0755 "$stage/librespeed-cli"
		(cd "$stage" && tar -czf "$g/librespeed-cli_1.0.14_linux_$a.tar.gz" librespeed-cli)
	done
	printf '[Unit]\nDescription=fixture unit generation %s\n' "$1" >"$g/speedtest-agent.service"
	(cd "$g" && sha256sum speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service >SHA256SUMS)
	(cd "$g" && sha256sum librespeed-cli_1.0.14_linux_amd64.tar.gz librespeed-cli_1.0.14_linux_arm64.tar.gz >checksums.txt)
	(cd "$g" && sha256sum -c SHA256SUMS >/dev/null && sha256sum -c checksums.txt >/dev/null) || fail "fixture checksum list for $1 is not self-consistent"
}
for gen in old new rollback; do build_gen "$gen"; done

# The generations must be intentionally different from each other.
for pair in old:new new:rollback old:rollback; do
	a="${pair%%:*}"
	b="${pair#*:}"
	for f in speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service \
		librespeed-cli_1.0.14_linux_amd64.tar.gz librespeed-cli_1.0.14_linux_arm64.tar.gz SHA256SUMS; do
		if cmp -s "$gens/$a/$f" "$gens/$b/$f"; then fail "fixture $f is identical in $a and $b"; fi
	done
done

sed "s|__CENTER_URL__|$center|" "$script" >"$work/install.sh"
grep -Fq "CENTER_URL=\"$center\"" "$work/install.sh" || fail "center URL was not substituted"

export PATH="$bin:$PATH"
export FIXTURE_CENTER="$center" FIXTURE_LIBRE="$libre_url" FIXTURE_GENS="$gens"
export FIXTURE_PLAN="$plan" FIXTURE_REQUESTS="$requests" FIXTURE_DENIED="$denied"
export FIXTURE_SIDE_LOG="$side" FIXTURE_TOKEN="$token" FIXTURE_TOKEN_COUNTER="$counter"

scenarios=0

reset_state() {
	rm -rf "$root"
	: >"$counter"
	: >"$requests"
	: >"$side"
}

run_install() { # uname-m value
	env SPEEDTEST_INSTALL_ROOT="$root" SPEEDTEST_INSTALL_UNAME_M="$1" \
		SPEEDTEST_LIBRESPEED_INSTALL_URL="$libre_url" \
		sh "$work/install.sh" --token "$token" --name "ac3 node" >"$log" 2>&1
}

enroll_lines() { wc -l <"$counter" | tr -d ' '; }
digest() { sha256sum "$1" | awk '{ print $1 }'; }
listed() { awk -v f="$2" '$2 == f || $2 == "*" f { print $1 }' "$1"; }

assert_no_token_in_log() {
	if grep -Fq -- "$token" "$log"; then fail "$1: installer output contains the fixture token"; fi
}

assert_untouched() { # label
	[ "$(enroll_lines)" = 0 ] || fail "$1: enrollment counter is not 0"
	[ ! -e "$root" ] || fail "$1: test root exists after rejection"
	for p in usr/local/bin/speedtest-agent usr/local/bin/librespeed-cli \
		etc/speedtest-agent/credential etc/speedtest-agent/config.yaml etc/speedtest-agent/.env \
		etc/systemd/system/speedtest-agent.service; do
		{ [ ! -e "$root/$p" ] && [ ! -L "$root/$p" ]; } || fail "$1: $p exists after rejection"
	done
	[ ! -s "$side" ] || fail "$1: user or systemd command was attempted"
}

assert_installed() { # generation arch label
	g="$gens/$1"
	if ! [ -s "$counter" ] || ! [ "$(cat "$counter")" = enroll ]; then
		fail "$3: expected exactly one matching enrollment"
	fi
	[ ! -s "$side" ] || fail "$3: user or systemd command was attempted"
	for pair in "usr/local/bin/speedtest-agent:speedtest-agent-linux-$2" \
		"etc/systemd/system/speedtest-agent.service:speedtest-agent.service"; do
		inst="$root/${pair%%:*}"
		art="${pair#*:}"
		want="$(listed "$g/SHA256SUMS" "$art")"
		{ [ -n "$want" ] && [ "$(digest "$inst")" = "$want" ]; } || fail "$3: digest of $art differs from the generation list"
		cmp -s "$g/$art" "$inst" || fail "$3: installed $art differs from generation $1"
	done
	arc="librespeed-cli_1.0.14_linux_$2.tar.gz"
	want="$(listed "$g/checksums.txt" "$arc")"
	if [ -z "$want" ] || ! [ "$(digest "$g/$arc")" = "$want" ]; then
		fail "$3: LibreSpeed archive digest differs from the list"
	fi
	tar -xOzf "$g/$arc" librespeed-cli | cmp -s - "$root/usr/local/bin/librespeed-cli" || fail "$3: installed LibreSpeed differs from generation $1"
	grep -Fq "generation=$1 arch=$2" "$root/usr/local/bin/speedtest-agent" || fail "$3: installed agent is not generation $1/$2"
	[ -f "$root/etc/speedtest-agent/credential" ] || fail "$3: credential not written"
	grep -Fxq "Checksum verified for speedtest-agent-linux-$2." "$log" || fail "$3: no agent checksum confirmation"
	grep -Fxq "Checksum verified for speedtest-agent.service." "$log" || fail "$3: no unit checksum confirmation"
	grep -Fq "Checksum verified for librespeed-cli (from checksummed archive $arc)." "$log" || fail "$3: no LibreSpeed checksum confirmation"
	assert_no_token_in_log "$3"
}

arches="amd64:x86_64 arm64:aarch64"

# Part 1: stable positive cases, each generation self-consistent (6 scenarios).
for gen in old new rollback; do
	for ap in $arches; do
		arch="${ap%%:*}"
		um="${ap#*:}"
		reset_state
		printf '* %s\n' "$gen" >"$plan"
		run_install "$um" || fail "stable $gen/$arch: installer failed"
		assert_installed "$gen" "$arch" "stable $gen/$arch"
		scenarios=$((scenarios + 1))
		printf 'ok: stable %s install on %s\n' "$gen" "$arch"
	done
done

# Part 2: mixed reads across the cutover, then one retry on a complete generation (8 scenarios).
for ap in $arches; do
	arch="${ap%%:*}"
	um="${ap#*:}"
	for defect in agent unit; do
		case "$defect" in
		agent) victim="speedtest-agent-linux-$arch" ;;
		unit) victim="speedtest-agent.service" ;;
		esac
		label="mixed $defect/$arch"
		reset_state
		printf '%s old\n* new\n' "$victim" >"$plan"
		if run_install "$um"; then fail "$label: mixed set was accepted"; fi
		grep -Fq "checksum mismatch for $victim; nothing was installed" "$log" || fail "$label: no checksum mismatch for $victim"
		if grep -Fq 'Installed under' "$log"; then fail "$label: installer reported success"; fi
		grep -Fxq "$victim old" "$requests" || fail "$label: old-generation artifact was not served"
		grep -Fxq "SHA256SUMS new" "$requests" || fail "$label: new checksum list was not served"
		if grep -Eq '^(librespeed|checksums)' "$requests"; then fail "$label: installer went past center verification"; fi
		assert_no_token_in_log "$label"
		assert_untouched "$label"
		scenarios=$((scenarios + 1))
		printf 'ok: %s rejected before enrollment and side effects\n' "$label"

		# Retry once with one complete generation (new).
		: >"$counter"
		: >"$requests"
		printf '* new\n' >"$plan"
		run_install "$um" || fail "$label retry: installer failed"
		assert_installed new "$arch" "$label retry"
		scenarios=$((scenarios + 1))
		printf 'ok: %s retry on complete new generation, one enrollment\n' "$label"
	done
done

[ ! -s "$denied" ] || fail "mock curl refused a URL outside the fixture set"
[ "$scenarios" -eq 14 ] || fail "expected 14 scenarios, ran $scenarios"
printf 'PASS: install AC3 (%s scenarios)\n' "$scenarios"
