#!/bin/sh
set -eu
umask 077

# Only the uploaded config may set these; private configs never define them.
PUBLIC_PROFILE=0
LIBRESPEED_LOCAL_JSON_B64=
CONFIG_FILE=$1
# shellcheck source=/dev/null
. "$CONFIG_FILE"
decode() { printf '%s' "$1" | base64 --decode; }
fail() { printf '%s\n' "$2" >&2; exit "$1"; }
CENTER_URL=$(decode "$CENTER_URL_B64")
NODE_NAME=$(decode "$NODE_NAME_B64")
WORK_DIR="/var/tmp/speedtest-installer-$INSTALL_ID"
BACKUP="$WORK_DIR/backup"
PREPARED=0
# MUTATED becomes 1 only once live files or the service may change.
MUTATED=0
# USER_MADE is 1 when this run created speedtest-agent before any mutation.
USER_MADE=0
# 1 only for public installs (written to the state file); lets restore/rollback handle librespeed-cli.
LIBRE_MANAGED=0
HAD_LIBRE=0
catalog=

restore() {
	result=$?
	trap - EXIT HUP INT TERM
	if [ "$PREPARED" -eq 1 ]; then
		exit "$result"
	fi
	if [ "$MUTATED" -eq 1 ] && [ -f "$WORK_DIR/state" ]; then
		# shellcheck source=/dev/null
		. "$WORK_DIR/state"
		systemctl disable --now speedtest-agent >/dev/null 2>&1 || true
		if [ "$HAD_BINARY" -eq 1 ]; then
			install -D -m 0755 "$BACKUP/usr/local/bin/speedtest-agent" /usr/local/bin/speedtest-agent
		else
			rm -f /usr/local/bin/speedtest-agent
		fi
		if [ "$LIBRE_MANAGED" -eq 1 ]; then
			rm -f /usr/local/bin/librespeed-cli
			if [ "$HAD_LIBRE" -eq 1 ]; then
				cp -a "$BACKUP/usr/local/bin/librespeed-cli" /usr/local/bin/librespeed-cli
			fi
		fi
		if [ "$HAD_UNIT" -eq 1 ]; then
			install -D -m 0644 "$BACKUP/etc/systemd/system/speedtest-agent.service" /etc/systemd/system/speedtest-agent.service
		else
			rm -f /etc/systemd/system/speedtest-agent.service
		fi
		if [ "$HAD_CONFIG" -eq 1 ]; then
			rm -rf /etc/speedtest-agent
			cp -a "$BACKUP/etc/speedtest-agent" /etc/speedtest-agent
		else
			rm -rf /etc/speedtest-agent
		fi
		if [ "$CREATED_USER" -eq 1 ]; then
			userdel -r speedtest-agent >/dev/null 2>&1 || true
		fi
		systemctl daemon-reload >/dev/null 2>&1 || true
		if [ "$WAS_ENABLED" -eq 1 ]; then systemctl enable speedtest-agent >/dev/null 2>&1 || true; fi
		if [ "$WAS_ACTIVE" -eq 1 ]; then systemctl start speedtest-agent >/dev/null 2>&1 || true; fi
	elif [ "$USER_MADE" -eq 1 ]; then
		# Pre-mutation failure: touch neither the service nor live files.
		userdel -r speedtest-agent >/dev/null 2>&1 || true
	fi
	rm -rf "$WORK_DIR" "$CONFIG_FILE"
	exit "$result"
}
trap restore EXIT HUP INT TERM

# Same syntax as the manual shell installer: absolute, no quoting needed, no .. component.
valid_catalog_path() {
	case "$1" in
	/*) ;;
	*) return 1 ;;
	esac
	case "$1" in
	*[!A-Za-z0-9._/+-]* | */../* | */..) return 1 ;;
	esac
	return 0
}

# Pinned LibreSpeed CLI: upstream librespeed/speedtest-cli, tag v1.0.14, LGPL-3.0.
# This is an upstream dependency pin, not a rights approval. Digests come from the official release API.
# There is deliberately no env/config override and no PATH lookup.
LIBRE_VERSION=1.0.14
LIBRE_BASE="https://github.com/librespeed/speedtest-cli/releases/download/v$LIBRE_VERSION"
LIBRE_CHECKSUMS_SHA256=1cd30f1c4a25b008f2a401ffb4d5617cf5d3b4bc9e44e873f44dd2f2fbd8b3c6
LIBRE_SHA256_AMD64=89800767ac14085c78a20847ebea23340f6c14a78de0a15c2ac7db8b565c961f
LIBRE_SHA256_ARM64=75e51a2494d03cb35a92ddbf862b40571a25a1526f3cf3dfa8b1d5d7bc622bd9

printf 'STP|detect|5\n'
[ "$(uname -s)" = "Linux" ] || { printf 'STP|unsupported|0\n'; exit 20; }
machine=$(uname -m)
case "$machine" in
	x86_64|amd64) arch=amd64 ;;
	aarch64|arm64) arch=arm64 ;;
	*) printf 'STP|unsupported|0\n'; exit 20 ;;
esac
command -v systemctl >/dev/null 2>&1 || exit 21
command -v install >/dev/null 2>&1 || exit 21

# Public installs: check the operator-approved catalog before any download or mutation.
ENV_FILE=/etc/speedtest-agent/.env
case "$PUBLIC_PROFILE" in
0) ;;
1)
	command -v runuser >/dev/null 2>&1 || exit 21
	command -v timeout >/dev/null 2>&1 || exit 21
	command -v tar >/dev/null 2>&1 || exit 21
	# curl is mandatory: wget cannot be relied on to enforce HTTPS across redirects.
	command -v curl >/dev/null 2>&1 || exit 21
	printf 'STP|catalog|10\n'
	catalog=$(decode "$LIBRESPEED_LOCAL_JSON_B64")
	if ! valid_catalog_path "$catalog"; then
		fail 23 "the LibreSpeed server list path must be absolute, use only letters, digits, dot, dash, underscore, plus and slash, and contain no .. segment"
	fi
	[ -f "$catalog" ] || fail 23 "the LibreSpeed server list was not found at the given path"
	previous=
	if [ -f "$ENV_FILE" ]; then
		# Data only: never source or evaluate the previous environment.
		previous=$(sed -n 's/^SPEEDTEST_LIBRESPEED_LOCAL_JSON=//p' "$ENV_FILE" | tail -n 1)
	fi
	if [ -n "$previous" ] && [ "$previous" != "$catalog" ] && valid_catalog_path "$previous" && [ -f "$previous" ]; then
		fail 24 "refusing to replace the existing valid LibreSpeed server list path"
	fi
	;;
*) fail 23 "unsupported install profile" ;;
esac

mkdir -p "$WORK_DIR"
# Traverse-only for the service user; backups below stay 0700 and root-only.
chmod 0711 "$WORK_DIR"
HAD_BINARY=0
HAD_UNIT=0
HAD_CONFIG=0
CREATED_USER=0
WAS_ACTIVE=0
WAS_ENABLED=0
if [ -e /usr/local/bin/speedtest-agent ]; then HAD_BINARY=1; fi
if [ -e /etc/systemd/system/speedtest-agent.service ]; then HAD_UNIT=1; fi
if [ -d /etc/speedtest-agent ]; then HAD_CONFIG=1; fi
# -L also catches a dangling symlink, which must be snapshotted and restored too.
if [ -e /usr/local/bin/librespeed-cli ] || [ -L /usr/local/bin/librespeed-cli ]; then HAD_LIBRE=1; fi
if id speedtest-agent >/dev/null 2>&1; then :; else CREATED_USER=1; fi
if systemctl is-active --quiet speedtest-agent; then WAS_ACTIVE=1; fi
if systemctl is-enabled --quiet speedtest-agent; then WAS_ENABLED=1; fi

binary="speedtest-agent-linux-$arch"
printf 'STP|download|20\n'
fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --max-time 120 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -T 120 -O "$2" "$1"
	else
		return 1
	fi
}
fetch "$CENTER_URL/download/$binary" "$WORK_DIR/$binary"
fetch "$CENTER_URL/download/SHA256SUMS" "$WORK_DIR/SHA256SUMS"
fetch "$CENTER_URL/download/speedtest-agent.service" "$WORK_DIR/speedtest-agent.service"

if [ "$PUBLIC_PROFILE" = 1 ]; then
	printf 'STP|librespeed|28\n'
	# HTTPS-only (including redirects), curl only; wget is never used for this artifact pair.
	fetch_https() {
		curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --max-time 120 -o "$2" "$1"
	}
	libre_archive="librespeed-cli_${LIBRE_VERSION}_linux_${arch}.tar.gz"
	case "$arch" in
	amd64) libre_pin=$LIBRE_SHA256_AMD64 ;;
	arm64) libre_pin=$LIBRE_SHA256_ARM64 ;;
	*) fail 27 "unsupported architecture for LibreSpeed CLI; nothing was installed" ;;
	esac
	fetch_https "$LIBRE_BASE/$libre_archive" "$WORK_DIR/$libre_archive" || fail 27 "could not download LibreSpeed CLI; nothing was installed"
	fetch_https "$LIBRE_BASE/checksums.txt" "$WORK_DIR/libre-checksums" || fail 27 "could not download LibreSpeed checksums; nothing was installed"
	actual=$(sha256sum "$WORK_DIR/libre-checksums" | awk '{ print $1 }')
	[ "$actual" = "$LIBRE_CHECKSUMS_SHA256" ] || fail 27 "LibreSpeed checksum list does not match the pinned digest; nothing was installed"
	expected=$(awk -v f="$libre_archive" '$2 == f || $2 == "*" f { print $1 }' "$WORK_DIR/libre-checksums")
	actual=$(sha256sum "$WORK_DIR/$libre_archive" | awk '{ print $1 }')
	if [ -z "$expected" ] || [ "$expected" != "$actual" ] || [ "$actual" != "$libre_pin" ]; then
		fail 27 "checksum mismatch for LibreSpeed CLI; nothing was installed"
	fi
	tar -xOzf "$WORK_DIR/$libre_archive" librespeed-cli > "$WORK_DIR/librespeed-cli" || fail 27 "invalid LibreSpeed archive; nothing was installed"
	[ -s "$WORK_DIR/librespeed-cli" ] || fail 27 "empty LibreSpeed executable; nothing was installed"
	chmod 0755 "$WORK_DIR/librespeed-cli"
fi

printf 'STP|verify|35\n'
expected=$(awk -v f="$binary" '$2 == f || $2 == "*" f { print $1 }' "$WORK_DIR/SHA256SUMS")
[ -n "$expected" ] || exit 22
actual=$(sha256sum "$WORK_DIR/$binary" | awk '{ print $1 }')
[ "$expected" = "$actual" ] || exit 22
expected=$(awk '$2 == "speedtest-agent.service" || $2 == "*speedtest-agent.service" { print $1 }' "$WORK_DIR/SHA256SUMS")
[ -n "$expected" ] || exit 22
actual=$(sha256sum "$WORK_DIR/speedtest-agent.service" | awk '{ print $1 }')
[ "$expected" = "$actual" ] || exit 22

if [ "$PUBLIC_PROFILE" = 1 ]; then
	# Validate with the verified agent's own parser before touching application files,
	# stopping the service, enrolling or starting. Root first, then as the service user.
	chmod 0755 "$WORK_DIR/$binary"
	if ! timeout 10 "$WORK_DIR/$binary" validate-librespeed-local-json --file "$catalog" >/dev/null </dev/null; then
		fail 25 "the LibreSpeed server list was rejected; nothing was installed"
	fi
	if [ "$CREATED_USER" -eq 1 ]; then
		useradd --system --home-dir /var/lib/speedtest-agent --create-home --shell /usr/sbin/nologin speedtest-agent
		USER_MADE=1
	fi
	if ! runuser -u speedtest-agent -- timeout 10 "$WORK_DIR/$binary" validate-librespeed-local-json --file "$catalog" >/dev/null </dev/null; then
		fail 26 "the LibreSpeed server list is not readable or valid for speedtest-agent; nothing was installed"
	fi
	# Version check as the service user, absolute staged path only (never PATH, never a speed run).
	version=$(runuser -u speedtest-agent -- timeout 5 "$WORK_DIR/librespeed-cli" --version 2>/dev/null </dev/null) ||
		fail 28 "LibreSpeed CLI cannot run as speedtest-agent; nothing was installed"
	version=$(printf '%s\n' "$version" | sed -n '1p')
	case "$version" in
	"librespeed-cli v$LIBRE_VERSION" | "librespeed-cli v$LIBRE_VERSION "*) ;;
	*) fail 28 "expected librespeed-cli v$LIBRE_VERSION; nothing was installed" ;;
	esac
fi

printf 'STP|user|50\n'
# Snapshot only now: everything before this point left live files and the service untouched.
mkdir -p "$BACKUP/usr/local/bin" "$BACKUP/etc/systemd/system"
chmod 0700 "$BACKUP"
if [ "$HAD_BINARY" -eq 1 ]; then
	cp -a /usr/local/bin/speedtest-agent "$BACKUP/usr/local/bin/speedtest-agent"
fi
if [ "$PUBLIC_PROFILE" = 1 ] && [ "$HAD_LIBRE" -eq 1 ]; then
	# cp -a keeps a symlink as a symlink and preserves mode, owner and times.
	cp -a /usr/local/bin/librespeed-cli "$BACKUP/usr/local/bin/librespeed-cli"
fi
if [ "$HAD_UNIT" -eq 1 ]; then
	cp -a /etc/systemd/system/speedtest-agent.service "$BACKUP/etc/systemd/system/speedtest-agent.service"
fi
if [ "$HAD_CONFIG" -eq 1 ]; then
	mkdir -p "$BACKUP/etc"
	cp -a /etc/speedtest-agent "$BACKUP/etc/speedtest-agent"
fi
printf 'HAD_BINARY=%s\nHAD_UNIT=%s\nHAD_CONFIG=%s\nCREATED_USER=%s\nWAS_ACTIVE=%s\nWAS_ENABLED=%s\n' \
	"$HAD_BINARY" "$HAD_UNIT" "$HAD_CONFIG" "$CREATED_USER" "$WAS_ACTIVE" "$WAS_ENABLED" > "$WORK_DIR/state"
if [ "$PUBLIC_PROFILE" = 1 ]; then
	printf 'LIBRE_MANAGED=1\nHAD_LIBRE=%s\n' "$HAD_LIBRE" >> "$WORK_DIR/state"
fi
chmod 0600 "$WORK_DIR/state"

# From here on, live files or the service may change; restore must undo them.
MUTATED=1
if [ "$CREATED_USER" -eq 1 ] && [ "$USER_MADE" -eq 0 ]; then
	useradd --system --home-dir /var/lib/speedtest-agent --create-home --shell /usr/sbin/nologin speedtest-agent
fi
install -d -m 0750 -o speedtest-agent -g speedtest-agent /etc/speedtest-agent
systemctl stop speedtest-agent >/dev/null 2>&1 || true
install -m 0755 "$WORK_DIR/$binary" /usr/local/bin/speedtest-agent
if [ "$PUBLIC_PROFILE" = 1 ]; then
	# Remove first so an existing symlink is replaced, never written through.
	rm -f /usr/local/bin/librespeed-cli
	install -m 0755 "$WORK_DIR/librespeed-cli" /usr/local/bin/librespeed-cli
fi
install -m 0644 "$WORK_DIR/speedtest-agent.service" /etc/systemd/system/speedtest-agent.service
printf 'SPEEDTEST_AGENT_CENTER=%s\n' "$CENTER_URL" > /etc/speedtest-agent/.env
if [ "$PUBLIC_PROFILE" = 1 ]; then
	printf 'SPEEDTEST_LIBRESPEED_BINARY=/usr/local/bin/librespeed-cli\n' >> /etc/speedtest-agent/.env
	printf 'SPEEDTEST_LIBRESPEED_LOCAL_JSON=%s\n' "$catalog" >> /etc/speedtest-agent/.env
fi
chown speedtest-agent:speedtest-agent /etc/speedtest-agent/.env
chmod 0640 /etc/speedtest-agent/.env

mkfifo "$WORK_DIR/token.pipe"
chown speedtest-agent:speedtest-agent "$WORK_DIR/token.pipe"
printf 'STP|enroll|70\n'
TOKEN=$(cat "$WORK_DIR/token.pipe")
rm -f "$WORK_DIR/token.pipe"
printf '%s\n' "$TOKEN" | runuser -u speedtest-agent -- /usr/local/bin/speedtest-agent enroll \
	--center "$CENTER_URL" --token-stdin --repair --name "$NODE_NAME"
unset TOKEN
chown speedtest-agent:speedtest-agent /etc/speedtest-agent/credential
chmod 0600 /etc/speedtest-agent/credential

printf 'STP|start|85\n'
systemctl daemon-reload
systemctl enable speedtest-agent
systemctl restart speedtest-agent
PREPARED=1
trap - EXIT HUP INT TERM
printf 'STP|prepared|90\n'
