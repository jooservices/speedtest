#!/bin/sh
# Exercises internal/center/install/install.sh against a fake download server in a
# temporary root: success, tampered download, unsupported architecture, bad input.
set -eu

here="$(cd "$(dirname "$0")/.." && pwd)"
script="$here/internal/center/install/install.sh"
mkdir -p "$here/.tmp"
work="$(mktemp -d "$here/.tmp/install-test.XXXXXX")"
server_pid=""
cleanup() {
	if [ -n "$server_pid" ]; then kill "$server_pid" 2>/dev/null || true; fi
	rm -rf "$work"
}
trap cleanup EXIT

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

# Fake release directory: a "binary" that records how it was called.
rel="$work/release"
mkdir -p "$rel"
cat >"$rel/speedtest-agent-linux-amd64" <<'EOF'
#!/bin/sh
if [ "$1" = validate-librespeed-local-json ]; then
	grep -q invalid "$3" && exit 1
	exit 0
fi
printf '%s\n' "$*" >"$(dirname "$SPEEDTEST_AGENT_CREDENTIAL")/enroll-args"
printf 'fake-credential' >"$SPEEDTEST_AGENT_CREDENTIAL"
EOF
cp "$rel/speedtest-agent-linux-amd64" "$rel/speedtest-agent-linux-arm64"
printf '\n# arm64 fixture\n' >>"$rel/speedtest-agent-linux-arm64"
printf '[Unit]\nDescription=fake\n' >"$rel/speedtest-agent.service"
(cd "$rel" && sha256sum speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service >SHA256SUMS)
cp "$rel/SHA256SUMS" "$work/SHA256SUMS-original"

cat >"$rel/librespeed-cli" <<'EOF'
#!/bin/sh
[ "$*" = "--version" ] || exit 2
echo "librespeed-cli v${FAKE_LIBRE_VERSION:-1.0.14} (fixture)"
EOF
for libre_arch in amd64 arm64; do
 (cd "$rel" && tar -czf "librespeed-cli_1.0.14_linux_${libre_arch}.tar.gz" librespeed-cli)
done
(cd "$rel" && sha256sum librespeed-cli_*.tar.gz >checksums.txt)

# Serve it on a free loopback port.
port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
mkdir -p "$work/www"
ln -s "$rel" "$work/www/download"
(cd "$work/www" && exec python3 -m http.server "$port" --bind 127.0.0.1 >"$work/server.log" 2>&1) &
server_pid=$!
i=0
until python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:$port/download/SHA256SUMS')" 2>/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 50 ] || fail "fake download server did not start"
	sleep 0.1
done
url="http://127.0.0.1:$port"
sed "s|__CENTER_URL__|$url|" "$script" >"$work/install.sh"

run_install() { # extra env first via env(1); args follow
	env SPEEDTEST_LIBRESPEED_INSTALL_URL="$url/download" SPEEDTEST_INSTALL_ROOT="$work/root" "$@"
}

check_verified_install() {
	cmp "$rel/speedtest-agent-linux-$1" "$work/root/usr/local/bin/speedtest-agent" || fail "wrong agent installed for $1"
	cmp "$rel/speedtest-agent.service" "$work/root/etc/systemd/system/speedtest-agent.service" || fail "different unit installed for $1"
	cmp "$rel/librespeed-cli" "$work/root/usr/local/bin/librespeed-cli" || fail "different LibreSpeed installed for $1"
	grep -Fxq "Checksum verified for speedtest-agent-linux-$1." "$2" || fail "no $1 checksum confirmation"
	grep -Fxq "Checksum verified for speedtest-agent.service." "$2" || fail "no service checksum confirmation"
	grep -Fq "Checksum verified for librespeed-cli (from checksummed archive librespeed-cli_1.0.14_linux_$1.tar.gz)." "$2" || fail "no LibreSpeed checksum confirmation for $1"
}

# 1. Success on amd64.
rm -rf "$work/root"
run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install.sh" --token tok123 --name "vm 1" >"$work/out1.log" 2>&1 || {
	cat "$work/out1.log" >&2
	fail "install failed"
}
[ -x "$work/root/usr/local/bin/librespeed-cli" ] || fail "LibreSpeed not installed"
[ -x "$work/root/usr/local/bin/speedtest-agent" ] || fail "binary not installed or not executable"
[ -f "$work/root/etc/systemd/system/speedtest-agent.service" ] || fail "service unit not installed"
args="$(cat "$work/root/etc/speedtest-agent/enroll-args")"
[ "$args" = "enroll --center $url --token tok123 --name vm 1" ] || fail "unexpected enrol arguments: $args"
[ -f "$work/root/etc/speedtest-agent/credential" ] || fail "credential not written"
grep -q "^SPEEDTEST_AGENT_CENTER=" "$work/root/etc/speedtest-agent/.env" || fail "center address not written for the service"
grep -q "^name: " "$work/root/etc/speedtest-agent/config.yaml" || fail "node name not written"
check_verified_install amd64 "$work/out1.log"
printf 'ok: AC2 install on amd64\n'

grep -q '^engine: librespeed$' "$work/root/etc/speedtest-agent/config.yaml" || fail "wrong seed engine"
grep -q '^SPEEDTEST_OOKLA_BINARY=/usr/local/bin/ookla-speedtest$' "$work/root/etc/speedtest-agent/.env" || fail "ambiguous speedtest alias"
grep -q 'enable LibreSpeed' "$work/out1.log" || fail "missing activation instructions"

# A supported node name containing "--upgrade" is a name, not a mode switch.
run_install SPEEDTEST_INSTALL_ROOT="$work/name-root" SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install.sh" --token tok --name "branch --upgrade edge" >"$work/name-upgrade.log" 2>&1 || {
	cat "$work/name-upgrade.log" >&2
	fail "a node name containing --upgrade was treated as an option"
}
args="$(cat "$work/name-root/etc/speedtest-agent/enroll-args")"
[ "$args" = "enroll --center $url --token tok --name branch --upgrade edge" ] || fail "unexpected enrol arguments: $args"
printf 'ok: node name containing --upgrade installs normally\n'

# A fresh install must not overwrite an existing installation.
cfg="$work/root/etc/speedtest-agent"
printf 'engine: ookla\ninterval: 15m\n' >"$cfg/config.yaml"
printf 'SPEEDTEST_OOKLA_BINARY=/custom/ookla\nSPEEDTEST_LIBRESPEED_SERVER_JSON=http://127.0.0.1:9091/list\n' >>"$cfg/.env"
printf 'existing-fixture' >"$cfg/credential"
(cd "$cfg" && sha256sum .env config.yaml credential enroll-args >"$work/before")
reinstall_arg="reenroll-$$-$(date +%s)"
if run_install sh "$work/install.sh" --token "$reinstall_arg" --name other >"$work/reinstall.log" 2>&1; then
 fail "installer accepted an existing enrollment"
fi
grep -q 'existing installation' "$work/reinstall.log" || fail "no reinstall remedy"
(cd "$cfg" && sha256sum -c "$work/before" >/dev/null) || fail "reinstall damaged configuration"
printf 'ok: existing enrollment and custom settings preserved\n'

# AC4: a valid checksum with an incompatible executable must not consume the token.
rm -rf "$work/root"
if run_install FAKE_LIBRE_VERSION=1.0.140 sh "$work/install.sh" --token t --name n >"$work/version.log" 2>&1; then
 fail "wrong LibreSpeed version accepted"
fi
grep -q "Expected librespeed-cli v1.0.14" "$work/version.log" || fail "no version remedy"
[ ! -e "$work/root" ] || fail "partial installation after version mismatch"
printf 'ok: incompatible version rejected before enrollment\n'

# LibreSpeed integrity is checked before either binary is installed.
rm -rf "$work/root"
cp "$rel/librespeed-cli_1.0.14_linux_amd64.tar.gz" "$work/libre-original"
printf 'tampered' >>"$rel/librespeed-cli_1.0.14_linux_amd64.tar.gz"
if run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install.sh" --token t --name n >"$work/libre-tamper.log" 2>&1; then
 fail "tampered LibreSpeed archive accepted"
fi
grep -q "checksum mismatch for LibreSpeed" "$work/libre-tamper.log" || fail "no LibreSpeed integrity error"
[ ! -e "$work/root/usr/local/bin/speedtest-agent" ] || fail "agent installed after LibreSpeed checksum failure"
[ ! -e "$work/root/usr/local/bin/librespeed-cli" ] || fail "LibreSpeed installed after checksum failure"
cp "$work/libre-original" "$rel/librespeed-cli_1.0.14_linux_amd64.tar.gz"
printf 'ok: tampered LibreSpeed archive refused before install\n'

# A tampered service unit is refused before any artifact is installed.
rm -rf "$work/root"
cp "$rel/speedtest-agent.service" "$work/service-original"
printf 'x' >>"$rel/speedtest-agent.service"
if run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install.sh" --token t --name n >"$work/unit-tamper.log" 2>&1; then
	cat "$work/unit-tamper.log" >&2
	fail "tampered service unit accepted"
fi
grep -q "checksum mismatch for speedtest-agent.service" "$work/unit-tamper.log" || fail "no service unit integrity error"
[ ! -e "$work/root" ] || fail "files were installed after service unit checksum failure"
[ ! -e "$work/root/usr/local/bin/speedtest-agent" ] || fail "agent installed after service unit checksum failure"
[ ! -e "$work/root/usr/local/bin/librespeed-cli" ] || fail "LibreSpeed installed after service unit checksum failure"
[ ! -e "$work/root/etc/systemd/system/speedtest-agent.service" ] || fail "service unit installed after checksum failure"
[ ! -e "$work/root/etc/systemd/system/multi-user.target.wants/speedtest-agent.service" ] || fail "service enabled after checksum failure"
cp "$work/service-original" "$rel/speedtest-agent.service"
printf 'ok: AC1 tampered service unit refused before install\n'

# A missing service unit checksum is refused before installation.
awk '$2 != "speedtest-agent.service" && $2 != "*speedtest-agent.service"' "$work/SHA256SUMS-original" >"$work/SHA256SUMS-without-unit"
cp "$work/SHA256SUMS-without-unit" "$rel/SHA256SUMS"
rm -rf "$work/root"
if run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install.sh" --token t --name n >"$work/unit-missing-checksum.log" 2>&1; then
	cat "$work/unit-missing-checksum.log" >&2
	fail "service unit without a checksum was accepted"
fi
grep -q "no checksum listed for speedtest-agent.service" "$work/unit-missing-checksum.log" || fail "no missing service unit checksum error"
[ ! -e "$work/root" ] || fail "files were installed without a service unit checksum"
[ ! -e "$work/root/usr/local/bin/speedtest-agent" ] || fail "agent installed without service unit checksum"
[ ! -e "$work/root/usr/local/bin/librespeed-cli" ] || fail "LibreSpeed installed without service unit checksum"
[ ! -e "$work/root/etc/systemd/system/speedtest-agent.service" ] || fail "service unit installed without checksum"
[ ! -e "$work/root/etc/systemd/system/multi-user.target.wants/speedtest-agent.service" ] || fail "service enabled without service unit checksum"
cp "$work/SHA256SUMS-original" "$rel/SHA256SUMS"
printf 'ok: AC3 service unit without checksum refused before install\n'

printf 'ok: AC4 the installer names each verified file\n'

# 2. arm64 picks the arm64 binary.
rm -rf "$work/root"
run_install SPEEDTEST_INSTALL_UNAME_M=aarch64 sh "$work/install.sh" --token t --name n >"$work/arm64.log" 2>&1 || fail "arm64 install failed"
check_verified_install arm64 "$work/arm64.log"
printf 'ok: AC2 install on arm64\n'

# 3. A tampered download is refused and nothing is installed.
rm -rf "$work/root"
printf 'tampered' >>"$rel/speedtest-agent-linux-amd64"
if run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install.sh" --token t --name n >"$work/out3.log" 2>&1; then
	fail "tampered binary was installed"
fi
grep -q "checksum mismatch" "$work/out3.log" || fail "no checksum mismatch message"
[ ! -e "$work/root/usr/local/bin/speedtest-agent" ] || fail "binary left behind after a checksum mismatch"
printf 'ok: tampered download refused\n'

# 4. Unsupported architecture.
if run_install SPEEDTEST_INSTALL_UNAME_M=riscv64 sh "$work/install.sh" --token t --name n >"$work/out4.log" 2>&1; then
	fail "unsupported architecture accepted"
fi
grep -q "unsupported architecture" "$work/out4.log" || fail "no unsupported architecture message"
printf 'ok: unsupported architecture refused\n'

# 5. Missing token and invalid name.
run_install sh "$work/install.sh" --name n >/dev/null 2>&1 && fail "missing token accepted"
run_install sh "$work/install.sh" --token t --name 'bad;name' >/dev/null 2>&1 && fail "unsafe node name accepted"
printf 'ok: input validation\n'



# 6. Not root and no test root: refuses.
if [ "$(id -u)" -ne 0 ]; then
	env -u SPEEDTEST_INSTALL_ROOT sh "$work/install.sh" --token t --name n >"$work/out6.log" 2>&1 && fail "non-root install accepted"
	grep -q "run as root" "$work/out6.log" || fail "no root hint"
	printf 'ok: refuses to run without root\n'
fi

# 7. Public upgrade (JOOST-246): install the public profile, publish a new release, upgrade in place.
sed "s|__INSTALL_PROFILE__|public|" "$work/install.sh" >"$work/install-public.sh"
resum() { (cd "$rel" && sha256sum speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service >SHA256SUMS); }
cp "$rel/speedtest-agent-linux-arm64" "$rel/speedtest-agent-linux-amd64"
printf '[Unit]\nDescription=fake\n' >"$rel/speedtest-agent.service"
resum
cp "$rel/speedtest-agent-linux-amd64" "$work/agent-v1"
cp "$rel/speedtest-agent.service" "$work/unit-v1"
rm -rf "$work/root"
mkdir -p "$work/root/opt"
printf '[]\n' >"$work/root/opt/servers.json"
run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install-public.sh" --token t --name n --librespeed-local-json /opt/servers.json >"$work/pub.log" 2>&1 || {
	cat "$work/pub.log" >&2
	fail "public install failed"
}
bin="$work/root/usr/local/bin/speedtest-agent"
unit="$work/root/etc/systemd/system/speedtest-agent.service"
cfg="$work/root/etc/speedtest-agent"
(cd "$cfg" && sha256sum .env config.yaml credential enroll-args >"$work/before-up")
(cd "$work/root/usr/local/bin" && sha256sum librespeed-cli >"$work/libre-before")
cp "$cfg/.env" "$work/env-good"
printf '\n# v2\n' >>"$rel/speedtest-agent-linux-amd64"
printf '[Unit]\nDescription=fake v2\n' >"$rel/speedtest-agent.service"
resum
run_upgrade() { run_install SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install-public.sh" --upgrade "$@"; }
unchanged() { # reason
	if ! cmp -s "$work/agent-v1" "$bin" || ! cmp -s "$work/unit-v1" "$unit"; then
		fail "$1: installed files changed"
	fi
}
refuse_upgrade() { # reason, extra arguments
	reason="$1"
	shift
	if run_upgrade "$@" >"$work/up.log" 2>&1; then
		fail "upgrade accepted: $reason"
	fi
	grep -q "$reason" "$work/up.log" || { cat "$work/up.log" >&2; fail "no reason mentioning: $reason"; }
	unchanged "$reason"
}
refuse_upgrade "takes no other argument" --token t --name n
sed 's|^SPEEDTEST_AGENT_CENTER=.*|SPEEDTEST_AGENT_CENTER=http://127.0.0.1:1|' "$work/env-good" >"$cfg/.env"
refuse_upgrade "different Center"
grep -v '^SPEEDTEST_LIBRESPEED_LOCAL_JSON=' "$work/env-good" >"$cfg/.env"
refuse_upgrade "incomplete installation"
cp "$work/env-good" "$cfg/.env"
mv "$cfg/credential" "$cfg/credential.real"
ln -s credential.real "$cfg/credential"
refuse_upgrade "must be a regular file"
rm "$cfg/credential"
mv "$cfg/credential.real" "$cfg/credential"
printf 'invalid' >"$work/root/opt/servers.json"
refuse_upgrade "server list was rejected"
printf '[]\n' >"$work/root/opt/servers.json"
mv "$work/root/opt/servers.json" "$work/root/opt/servers.real"
ln -s servers.real "$work/root/opt/servers.json"
refuse_upgrade "must not be a symlink"
rm "$work/root/opt/servers.json"
mv "$work/root/opt/servers.real" "$work/root/opt/servers.json"
if run_install SPEEDTEST_INSTALL_ROOT="$work/empty" sh "$work/install-public.sh" --upgrade >"$work/up.log" 2>&1; then
	fail "upgrade accepted without an installation"
fi
grep -q "no installation found" "$work/up.log" || fail "no missing installation reason"
if run_install sh "$work/install.sh" --upgrade >"$work/up.log" 2>&1; then
	fail "upgrade accepted by a non-public installer"
fi
grep -q "public agent installer" "$work/up.log" || fail "no public-only reason"
if [ "$(id -u)" -ne 0 ]; then
	chmod 0555 "$work/root/etc/systemd/system"
	if run_upgrade >"$work/up.log" 2>&1; then
		chmod 0755 "$work/root/etc/systemd/system"
		fail "upgrade accepted although staging failed"
	fi
	chmod 0755 "$work/root/etc/systemd/system"
	grep -q "upgrade failed" "$work/up.log" || fail "no staging failure reason"
	unchanged "staging failure"
	[ -z "$(find "$work/root" -name '*.new.*' -o -name '*.old.*')" ] || fail "staging failure left files behind"
fi
# Only one upgrade at a time: a held lock is refused and left alone.
mkdir "$bin.lock"
refuse_upgrade "another upgrade"
[ -d "$bin.lock" ] || fail "a refused upgrade removed another upgrade's lock"
rmdir "$bin.lock"
# A rename that fails after the agent was already replaced restores both previous files with their modes.
# The failing mv exists only on this run's PATH; the installer has no fault hook.
chmod 0751 "$bin"
chmod 0640 "$unit"
modes="$(stat -c '%a' "$bin" "$unit")"
mkdir "$work/fakebin"
cat >"$work/fakebin/mv" <<'EOF'
#!/bin/sh
for a; do src=$dst; dst=$a; done
case "$src" in *.new.*) [ "$dst" != "$FAULT_MV_TARGET" ] || exit 1 ;; esac
exec "$REAL_MV" "$@"
EOF
chmod 0755 "$work/fakebin/mv"
libre_requests="$(grep -c librespeed "$work/server.log" || true)"
if run_install PATH="$work/fakebin:$PATH" REAL_MV="$(command -v mv)" FAULT_MV_TARGET="$unit" SPEEDTEST_INSTALL_UNAME_M=x86_64 sh "$work/install-public.sh" --upgrade >"$work/up.log" 2>&1; then
	fail "upgrade accepted although the unit rename failed"
fi
grep -q "upgrade failed" "$work/up.log" || { cat "$work/up.log" >&2; fail "no rename failure reason"; }
grep -q "were restored" "$work/up.log" || { cat "$work/up.log" >&2; fail "no restore confirmation"; }
unchanged "rename failure"
[ "$(stat -c '%a' "$bin" "$unit")" = "$modes" ] || fail "rename failure changed file modes"
(cd "$cfg" && sha256sum -c "$work/before-up" >/dev/null) || fail "rename failure changed the credential or settings"
(cd "$work/root/usr/local/bin" && sha256sum -c "$work/libre-before" >/dev/null) || fail "rename failure changed LibreSpeed"
[ "$(grep -c librespeed "$work/server.log" || true)" = "$libre_requests" ] || fail "upgrade downloaded LibreSpeed"
[ -z "$(find "$work/root" -name '*.new.*' -o -name '*.old.*' -o -name '*.lock')" ] || fail "rename failure left files behind"
printf 'ok: mid-rename failure restores both files and modes\n'
run_upgrade >"$work/up.log" 2>&1 || {
	cat "$work/up.log" >&2
	fail "upgrade failed"
}
cmp "$rel/speedtest-agent-linux-amd64" "$bin" || fail "agent not upgraded"
cmp "$rel/speedtest-agent.service" "$unit" || fail "unit not upgraded"
(cd "$cfg" && sha256sum -c "$work/before-up" >/dev/null) || fail "upgrade changed the credential or settings"
(cd "$work/root/usr/local/bin" && sha256sum -c "$work/libre-before" >/dev/null) || fail "upgrade changed LibreSpeed"
grep -Fxq "Checksum verified for speedtest-agent-linux-amd64." "$work/up.log" || fail "no agent checksum confirmation"
grep -Fxq "Checksum verified for speedtest-agent.service." "$work/up.log" || fail "no unit checksum confirmation"
if grep -qi librespeed "$work/up.log"; then fail "upgrade touched LibreSpeed"; fi
[ -z "$(find "$work/root" -name '*.new.*' -o -name '*.old.*')" ] || fail "upgrade left staging files behind"
run_upgrade >"$work/up.log" 2>&1 || fail "repeated upgrade failed"
grep -q "nothing to do" "$work/up.log" || fail "repeated upgrade was not a no-op"
printf 'ok: public upgrade installs in place, preserves settings, refuses unsafe input and repeats as a no-op\n'
printf 'PASS: install script\n'
