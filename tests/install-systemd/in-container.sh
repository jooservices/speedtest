#!/bin/sh
set -eu

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

attempt=0
until systemctl is-active --quiet default.target; do
	attempt=$((attempt + 1))
	[ "$attempt" -lt 100 ] || fail 'systemd did not reach default.target'
	sleep 0.1
done

# The mounted fixture is read-only. Change only a private copy inside the container.
www="$(mktemp -d /root/fixture.XXXXXX)"
cp -R /test/www/download "$www/"
python3 -m http.server 18080 --bind 127.0.0.1 --directory "$www" >/tmp/install-systemd-http.log 2>&1 &
server_pid=$!
trap 'kill "$server_pid" 2>/dev/null || true' EXIT

attempt=0
until curl -fsS http://127.0.0.1:18080/download/SHA256SUMS >/dev/null 2>&1; do
	attempt=$((attempt + 1))
	[ "$attempt" -lt 50 ] || fail 'fake download server did not start'
	sleep 0.1
done

install_fixture() {
	env SPEEDTEST_LIBRESPEED_INSTALL_URL=http://127.0.0.1:18080/download \
		sh /test/install.sh --token systemd-test-token --name systemd-test >/tmp/install-systemd-install.log 2>&1
}

require_refusal() {
	if install_fixture; then fail "installer accepted an unverified service unit"; fi
	grep -Fq "$1" /tmp/install-systemd-install.log || fail "missing refusal reason for service unit"
	for file in /etc/systemd/system/speedtest-agent.service /usr/local/bin/speedtest-agent /usr/local/bin/librespeed-cli; do
		[ ! -e "$file" ] || fail "unexpected artifact $file after checksum failure"
	done
	if systemctl is-enabled --quiet speedtest-agent || systemctl is-active --quiet speedtest-agent; then
		fail 'service enabled or started despite checksum failure'
	fi
}

printf '\n# fixture changed after checksum generation\n' >>"$www/download/speedtest-agent.service"
require_refusal 'checksum mismatch for speedtest-agent.service'
cp /test/www/download/speedtest-agent.service "$www/download/"
grep -v 'speedtest-agent[.]service$' /test/www/download/SHA256SUMS >"$www/download/SHA256SUMS"
require_refusal 'no checksum listed for speedtest-agent.service'
cp /test/www/download/SHA256SUMS "$www/download/"
printf 'ok: systemd install refused changed and unlisted service units before any installation\n'

if ! install_fixture; then
	tail -n 20 /tmp/install-systemd-install.log >&2
	fail 'installer failed under systemd'
fi
[ -f /etc/systemd/system/speedtest-agent.service ] || fail 'agent unit was not installed'
systemctl is-enabled --quiet speedtest-agent || fail 'agent unit was not enabled'
systemctl is-active --quiet speedtest-agent || {
	systemctl status speedtest-agent --no-pager >&2 || true
	fail 'agent unit was not active'
}
printf 'ok: installer installed, enabled, and started speedtest-agent under systemd\n'

if ! sh /test/uninstall.sh >/tmp/install-systemd-uninstall.log 2>&1; then
	tail -n 20 /tmp/install-systemd-uninstall.log >&2
	fail 'uninstall path failed under systemd'
fi
[ ! -e /etc/systemd/system/speedtest-agent.service ] || fail 'agent unit remained after uninstall'
[ ! -e /usr/local/bin/speedtest-agent ] || fail 'agent binary remained after uninstall'
if systemctl is-active --quiet speedtest-agent; then fail 'agent service remained active after uninstall'; fi
if systemctl is-enabled --quiet speedtest-agent; then fail 'agent service remained enabled after uninstall'; fi
printf 'PASS: uninstall removed the unit and binary and stopped/disabled the service\n'
