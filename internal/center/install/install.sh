#!/bin/sh
# Speedtest agent installer, served by the command center at /install.sh.
#
#   curl -fsSL https://CENTER/install.sh | sudo sh -s -- --token TOKEN --name NAME
#
# It downloads the agent for this machine from the command center, checks the
# SHA-256 sums of the agent, unit and LibreSpeed archive, installs it as a systemd service under a dedicated user and
# enrols it with the one-time token. The token is single use and expires; it is
# briefly visible in the process list while enrolling.
#
# Upgrade a public install in place (keeps credential, settings and LibreSpeed):
#
#   curl -fsSL https://CENTER/install.sh | sudo sh -s -- --upgrade
#
# Test hooks (never needed in normal use): SPEEDTEST_INSTALL_ROOT installs under
# that directory without a dedicated user or systemd; SPEEDTEST_INSTALL_UNAME_M
# overrides the detected machine architecture.
set -eu

CENTER_URL="__CENTER_URL__"
ROOT="${SPEEDTEST_INSTALL_ROOT:-}"
install_profile='__INSTALL_PROFILE__'

usage() {
	cat <<'EOF'
Usage: install.sh --token TOKEN --name NAME [--librespeed-local-json PATH]
       install.sh --upgrade

  --token TOKEN   one-time enrolment token shown by the dashboard
  --name NAME     name of this node (letters, digits, dot, dash, underscore, space)
  --librespeed-local-json PATH
                  absolute path on this node of the operator-approved LibreSpeed
                  server list (public agent; or set SPEEDTEST_LIBRESPEED_LOCAL_JSON)

  --upgrade       public agent only: replace the installed agent and unit with this Center's
                  pinned release. Keeps credential, config.yaml, .env and LibreSpeed; takes
                  no other argument.
EOF
}

die() {
	printf 'install: %s\n' "$*" >&2
	exit 1
}

token=""
name=""
catalog="${SPEEDTEST_LIBRESPEED_LOCAL_JSON:-}"
upgrade=0
nargs=$#
while [ $# -gt 0 ]; do
	case "$1" in
	--token)
		[ $# -ge 2 ] || { usage >&2; exit 2; }
		token="$2"
		shift 2
		;;
	--name)
		[ $# -ge 2 ] || { usage >&2; exit 2; }
		name="$2"
		shift 2
		;;
	--librespeed-local-json)
		[ $# -ge 2 ] || { usage >&2; exit 2; }
		catalog="$2"
		shift 2
		;;
	--upgrade)
		upgrade=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		printf 'install: unknown option: %s\n' "$1" >&2
		usage >&2
		exit 2
		;;
	esac
done
if [ "$upgrade" -eq 1 ]; then
	[ "$install_profile" = "public" ] || die "--upgrade is only supported by the public agent installer"
	if [ "$nargs" -ne 1 ] || [ -n "$catalog" ]; then die "--upgrade takes no other argument and no SPEEDTEST_LIBRESPEED_LOCAL_JSON; the installed settings are used unchanged"; fi
fi
if [ "$upgrade" -eq 0 ] && { [ -z "$token" ] || [ -z "$name" ]; }; then
	usage >&2
	exit 2
fi
case "$name" in
*[!A-Za-z0-9._\ -]*) die "the node name may only contain letters, digits, dot, dash, underscore and space" ;;
esac
if [ "${#name}" -gt 64 ]; then die "the node name is too long (64 characters at most)"; fi

[ "$(uname -s)" = "Linux" ] || die "this installer supports Linux only"
if [ -z "$ROOT" ] && [ "$(id -u)" -ne 0 ]; then
	die "run as root, for example: curl -fsSL $CENTER_URL/install.sh | sudo sh -s -- --token ... --name ..."
fi

bin="$ROOT/usr/local/bin/speedtest-agent"
unit="$ROOT/etc/systemd/system/speedtest-agent.service"
cfg="$ROOT/etc/speedtest-agent"
if [ "$upgrade" -eq 0 ]; then
	# Enrollment replaces credentials. Only a fresh installation may seed files.
	for file in credential config.yaml .env; do
		if [ -e "$cfg/$file" ] || [ -L "$cfg/$file" ]; then
			if [ "$install_profile" = "public" ]; then
				die "existing installation detected. Run install.sh --upgrade to upgrade it, or use the agent update or repair procedure to preserve local settings and credentials."
			fi
			die "existing installation detected. Use the agent update or repair procedure to preserve local settings and credentials."
		fi
	done
else
	# Upgrade: everything comes from the installed files, which must be a complete public installation.
	if [ ! -d "$cfg" ] || [ -L "$cfg" ]; then
		die "no installation found in /etc/speedtest-agent (it must be a real directory); install first with --token and --name"
	fi
	for path in "$cfg/credential" "$cfg/config.yaml" "$cfg/.env" "$bin" "$ROOT/usr/local/bin/librespeed-cli" "$unit"; do
		if [ ! -f "$path" ] || [ -L "$path" ]; then
			die "incomplete or unsupported installation: $path must be a regular file, not missing or a symlink"
		fi
	done
	[ -n "$ROOT" ] || id speedtest-agent >/dev/null 2>&1 || die "the speedtest-agent user is missing; this is not a supported installation"
	env_value() { # key: the single value in .env, empty if missing or repeated
		awk -v k="$1" 'index($0, k "=") == 1 { n++; v = substr($0, length(k) + 2) } END { if (n == 1) print v }' "$cfg/.env"
	}
	if [ "$(env_value SPEEDTEST_AGENT_CENTER)" != "$CENTER_URL" ]; then
		die "this installation is enrolled with a different Center (or has no single SPEEDTEST_AGENT_CENTER); run the upgrade from the Center it belongs to"
	fi
	if [ "$(env_value SPEEDTEST_LIBRESPEED_BINARY)" != "/usr/local/bin/librespeed-cli" ]; then
		die "incomplete installation: SPEEDTEST_LIBRESPEED_BINARY must be set once to /usr/local/bin/librespeed-cli in .env"
	fi
	catalog="$(env_value SPEEDTEST_LIBRESPEED_LOCAL_JSON)"
	if [ -z "$catalog" ]; then
		die "incomplete installation: SPEEDTEST_LIBRESPEED_LOCAL_JSON must be set once in .env (the public agent needs an operator-approved server list)"
	fi
fi

# Check the server-list option before any download. The path is later written to a dotenv file, so allow only
# characters that need no quoting.
if [ -z "$catalog" ] && [ "$install_profile" = "public" ]; then
	die "the public agent needs an operator-approved LibreSpeed server list: pass --librespeed-local-json /absolute/path.json"
fi
if [ -n "$catalog" ]; then
	[ "$install_profile" = "public" ] || die "--librespeed-local-json is only used by the public agent installer"
	case "$catalog" in
	/*) ;;
	*) die "the LibreSpeed server list path must be absolute" ;;
	esac
	case "$catalog" in
	*[!A-Za-z0-9._/+-]* | */../* | */..) die "the LibreSpeed server list path may only contain letters, digits, dot, dash, underscore, plus and slash, without .. segments" ;;
	esac
	[ -f "$ROOT$catalog" ] || die "the LibreSpeed server list was not found at the given path"
	[ "$upgrade" -eq 0 ] || [ ! -L "$ROOT$catalog" ] || die "the installed LibreSpeed server list must not be a symlink"
fi

machine="${SPEEDTEST_INSTALL_UNAME_M:-$(uname -m)}"
case "$machine" in
x86_64 | amd64) arch="amd64" ;;
aarch64 | arm64) arch="arm64" ;;
*) die "unsupported architecture: $machine (supported: x86_64, aarch64)" ;;
esac
binary="speedtest-agent-linux-$arch"

tmp="$(mktemp -d)"
state=0 # 1 while staging an upgrade, 2 once live files may have changed
have_lock=0
lock="$bin.lock"
upgrade_rollback() { # put back the exact previous files (same inodes: content, mode, owner), then restart the old service
	trap '' HUP INT TERM
	state=0
	ok=0
	for f in "$bin" "$unit"; do
		backup="$f.old.$$"
		[ -e "$backup" ] || continue
		# An incomplete activation can leave the live file at the same inode as its backup.
		if target_inode="$(stat -c '%d:%i' "$f" 2>/dev/null)" &&
			backup_inode="$(stat -c '%d:%i' "$backup")" &&
			[ "$target_inode" = "$backup_inode" ]; then
			rm -f "$backup" || ok=1
		else
			mv -f "$backup" "$f" || ok=1
		fi
	done
	rm -f "$bin.new.$$" "$unit.new.$$"
	if [ "$ok" -ne 0 ]; then
		printf 'install: the previous files could not be restored; they are kept as %s.old.%s and %s.old.%s\n' "$bin" "$$" "$unit" "$$" >&2
		return 1
	fi
	if [ -z "$ROOT" ] && ! { systemctl daemon-reload && systemctl restart speedtest-agent; }; then
		printf 'install: the previous agent and unit were restored but the service could not be restarted\n' >&2
		return 1
	fi
	printf 'install: the previous agent and unit were restored\n' >&2
}
cleanup() {
	case "$state" in
	1) rm -f "$bin.new.$$" "$unit.new.$$" "$bin.old.$$" "$unit.old.$$" ;;
	2) upgrade_rollback || true ;;
	esac
	if [ "$have_lock" -eq 1 ]; then rmdir "$lock" 2>/dev/null || true; fi
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

fetch() { # url destination
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --max-time 120 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -T 120 -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

printf 'Downloading %s from %s\n' "$binary" "$CENTER_URL"
fetch "$CENTER_URL/download/$binary" "$tmp/$binary" || die "could not download the agent"
fetch "$CENTER_URL/download/SHA256SUMS" "$tmp/SHA256SUMS" || die "could not download the checksum list"
fetch "$CENTER_URL/download/speedtest-agent.service" "$tmp/speedtest-agent.service" || die "could not download the service unit"

verify_center_file() {
	expected="$(awk -v f="$1" '$2 == f || $2 == "*" f { print $1 }' "$tmp/SHA256SUMS")"
	[ -n "$expected" ] || die "no checksum listed for $1"
	actual="$(sha256sum "$tmp/$1" | awk '{ print $1 }')"
	[ "$expected" = "$actual" ] || die "checksum mismatch for $1; nothing was installed"
	printf 'Checksum verified for %s.\n' "$1"
}

verify_center_file "$binary"
verify_center_file speedtest-agent.service

validate_catalog() {
	chmod 0755 "$tmp/$binary"
	if [ -z "$ROOT" ]; then
		chmod 0711 "$tmp"
		runuser -u speedtest-agent -- timeout 10 "$tmp/$binary" validate-librespeed-local-json --file "$catalog" ||
			die "the LibreSpeed server list was rejected for speedtest-agent; nothing was installed"
	else
		timeout 10 "$tmp/$binary" validate-librespeed-local-json --file "$ROOT$catalog" ||
			die "the LibreSpeed server list was rejected; nothing was installed"
	fi
}

if [ "$upgrade" -eq 1 ]; then
	# Only the agent and unit change; credential, settings and LibreSpeed stay as installed.
	validate_catalog
	# One upgrade at a time; only the process that created the lock directory removes it.
	mkdir "$lock" 2>/dev/null || die "another upgrade is in progress (remove $lock if none is running)"
	have_lock=1
	if cmp -s "$tmp/$binary" "$bin" && cmp -s "$tmp/speedtest-agent.service" "$unit"; then
		printf 'The installed agent and unit already match this Center; nothing to do.\n'
		exit 0
	fi
	# Stage beside the installed files (same filesystem), keep the old ones as hard links and rename each
	# file into place. Nothing live changes before the first rename, so an earlier failure leaves the
	# service alone. A failure after that, or INT/TERM, restores the previous files (see cleanup).
	state=1
	if ! { install -m 0755 "$tmp/$binary" "$bin.new.$$" &&
		install -m 0644 "$tmp/speedtest-agent.service" "$unit.new.$$" &&
		ln "$bin" "$bin.old.$$" && ln "$unit" "$unit.old.$$"; }; then
		die "upgrade failed before any installed file changed; the service was not restarted"
	fi
	state=2
	if mv -f "$bin.new.$$" "$bin" && mv -f "$unit.new.$$" "$unit" &&
		{ [ -n "$ROOT" ] || { systemctl daemon-reload && systemctl restart speedtest-agent && sleep 3 && systemctl is-active --quiet speedtest-agent; }; }; then
		state=0
		rm -f "$bin.old.$$" "$unit.old.$$"
		printf 'Upgraded the agent and unit from %s.\n' "$CENTER_URL"
		exit 0
	fi
	die "upgrade failed"
fi

# Verify LibreSpeed before installing either executable.
libre_version="${SPEEDTEST_LIBRESPEED_INSTALL_VERSION:-1.0.14}"
case "$libre_version" in *[!0-9.]* | '') die "invalid LibreSpeed version" ;; esac
libre_base="${SPEEDTEST_LIBRESPEED_INSTALL_URL:-https://github.com/librespeed/speedtest-cli/releases/download/v$libre_version}"
libre_archive="librespeed-cli_${libre_version}_linux_${arch}.tar.gz"
fetch "$libre_base/$libre_archive" "$tmp/$libre_archive" || die "could not download LibreSpeed"
fetch "$libre_base/checksums.txt" "$tmp/libre-checksums" || die "could not download LibreSpeed checksums"
expected="$(awk -v f="$libre_archive" '$2 == f || $2 == "*" f { print $1 }' "$tmp/libre-checksums")"
actual="$(sha256sum "$tmp/$libre_archive" | awk '{ print $1 }')"
if [ -z "$expected" ] || [ "$expected" != "$actual" ]; then die "checksum mismatch for LibreSpeed; nothing was installed"; fi
printf 'Checksum verified for librespeed-cli (from checksummed archive %s).\n' "$libre_archive"
tar -xOzf "$tmp/$libre_archive" librespeed-cli >"$tmp/librespeed-cli" || die "invalid LibreSpeed archive"
[ -s "$tmp/librespeed-cli" ] || die "empty LibreSpeed executable"

# Check the verified download before replacing files or consuming the token.
# Never probe programs found on PATH, which may be unrelated wrappers.
chmod 0755 "$tmp/librespeed-cli"
if [ -z "$ROOT" ]; then
	id speedtest-agent >/dev/null 2>&1 ||
		useradd --system --home-dir /var/lib/speedtest-agent --create-home --shell /usr/sbin/nologin speedtest-agent
	chmod 0711 "$tmp"
	version="$(runuser -u speedtest-agent -- timeout 5 "$tmp/librespeed-cli" --version)" || die "LibreSpeed cannot run as speedtest-agent. Check architecture and executable permissions."
else
	version="$(timeout 5 "$tmp/librespeed-cli" --version)" || die "LibreSpeed cannot run. Check architecture and executable permissions."
fi
case "$version" in
"librespeed-cli v$libre_version"|"librespeed-cli v$libre_version "*) ;;
*) die "Expected librespeed-cli v$libre_version. Check the release archive." ;;
esac

# Validate the server list with the agent's own parser before any file is replaced, the token is used or a
# service starts. Real mode runs as the service account against the verified download in the traversable $tmp.
if [ -n "$catalog" ]; then validate_catalog; fi

install -d -m 0755 "$ROOT/usr/local/bin"
install -m 0755 "$tmp/librespeed-cli" "$ROOT/usr/local/bin/librespeed-cli"
install -m 0755 "$tmp/$binary" "$ROOT/usr/local/bin/speedtest-agent"

seed_config() {
	dir="$ROOT/etc/speedtest-agent"
	printf 'SPEEDTEST_AGENT_CENTER=%s\n' "$CENTER_URL" >"$dir/.env"
	# Use unambiguous paths. The generic speedtest alias may be Python's local CLI.
	case "$install_profile" in
	public)
		printf 'SPEEDTEST_LIBRESPEED_BINARY=/usr/local/bin/librespeed-cli\n' >>"$dir/.env"
		printf 'SPEEDTEST_LIBRESPEED_LOCAL_JSON=%s\n' "$catalog" >>"$dir/.env"
		;;
	*)
		printf 'SPEEDTEST_LIBRESPEED_BINARY=/usr/local/bin/librespeed-cli\nSPEEDTEST_OOKLA_BINARY=/usr/local/bin/ookla-speedtest\n' >>"$dir/.env"
		;;
	esac
	printf 'name: %s\nengine: librespeed\n' "$name" >"$dir/config.yaml"
	printf 'After the first heartbeat, enable LibreSpeed under Node settings and save engine schedules. Configure any private server list before enabling.\n'
}

if [ -z "$ROOT" ]; then
	install -d -m 0750 -o speedtest-agent -g speedtest-agent /etc/speedtest-agent
	runuser -u speedtest-agent -- /usr/local/bin/speedtest-agent enroll --center "$CENTER_URL" --token "$token" --name "$name"
	seed_config
	chown speedtest-agent:speedtest-agent /etc/speedtest-agent/.env /etc/speedtest-agent/config.yaml
	chmod 0640 /etc/speedtest-agent/.env /etc/speedtest-agent/config.yaml
	install -m 0644 "$tmp/speedtest-agent.service" /etc/systemd/system/speedtest-agent.service
	systemctl daemon-reload
	systemctl enable --now speedtest-agent
	printf 'The agent is installed and running as the speedtest-agent service.\n'
else
	install -d -m 0750 "$ROOT/etc/speedtest-agent"
	SPEEDTEST_AGENT_CREDENTIAL="$ROOT/etc/speedtest-agent/credential" \
		SPEEDTEST_AGENT_CONFIG="$ROOT/etc/speedtest-agent/config.yaml" \
		"$ROOT/usr/local/bin/speedtest-agent" enroll --center "$CENTER_URL" --token "$token" --name "$name"
	seed_config
	install -d -m 0755 "$ROOT/etc/systemd/system"
	install -m 0644 "$tmp/speedtest-agent.service" "$ROOT/etc/systemd/system/speedtest-agent.service"
	printf 'Installed under %s (test mode: no user, no systemd).\n' "$ROOT"
fi
