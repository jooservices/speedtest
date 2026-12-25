#!/usr/bin/env bash
# Tests the staging interval defaults of deploy/docker/entrypoint.sh, node-entrypoint.sh and nodes.sh.
# psql, curl, docker and the speedtest binaries are fakes that only log their arguments, so no database,
# Docker daemon or network is needed. Each script runs under env -i so the caller's STAGING_* values never leak in.
set -euo pipefail

here="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$here/.tmp"
work="$(mktemp -d "$here/.tmp/docker-staging-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT

bin="$work/bin"
mkdir -p "$bin"
export PATH="$bin:$PATH"

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

# Fakes: every call is appended to $FAKE_LOG_DIR/calls.log.
# shellcheck disable=SC2016 # the fake's body must expand when the fake runs, not here
fake_logger='printf "%s %s\n" "$(basename "$0")" "$*" >> "$FAKE_LOG_DIR/calls.log"'
printf '#!/usr/bin/env bash\n%s\n' "$fake_logger" >"$bin/psql"
printf '#!/usr/bin/env bash\n%s\n' "$fake_logger" >"$bin/docker"
printf '#!/usr/bin/env bash\n%s\n' "$fake_logger" >"$bin/speedtest-migrate"
# speedtest-center seed-admin must be given --password-env NAME and NAME must be set and non-empty.
cat >"$bin/speedtest-center" <<'EOF'
#!/usr/bin/env bash
printf 'speedtest-center %s\n' "$*" >> "$FAKE_LOG_DIR/calls.log"
if [ "${1:-}" = seed-admin ]; then
	[ "${2:-}" = --password-env ] && [ -n "${3:-}" ] || { echo 'seed-admin: --password-env NAME required' >&2; exit 2; }
	[ -n "${!3:-}" ] || { echo "seed-admin: $3 is empty" >&2; exit 2; }
	[ -z "${FAKE_SEED_FAIL:-}" ] || { echo 'seed-admin: failed' >&2; exit 3; }
else
	printf 'center-addr %s\n' "${SPEEDTEST_HTTP_ADDR:-}" >> "$FAKE_LOG_DIR/calls.log"
fi
EOF
cat >"$bin/speedtest-agent" <<'EOF'
#!/usr/bin/env bash
printf 'speedtest-agent %s\n' "$*" >> "$FAKE_LOG_DIR/calls.log"
if [ "${1:-}" = run ]; then printf 'agent-center %s\n' "${SPEEDTEST_AGENT_CENTER:-}" >> "$FAKE_LOG_DIR/calls.log"; fi
EOF
cat >"$bin/curl" <<'EOF'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >> "$FAKE_LOG_DIR/calls.log"
method=GET url="" headers=0 code=0
while [ $# -gt 0 ]; do
	case "$1" in
	-X) method="$2"; shift ;;
	-D) headers=1 ;;
	-w) code=1; shift ;;
	http://*) url="$1" ;;
	esac
	shift
done
if [ "$headers" = 1 ]; then printf 'HTTP/1.1 200 OK\r\nETag: "7"\r\n\r\n'; exit 0; fi
if [ "$code" = 1 ]; then printf '200'; exit 0; fi
case "$url" in
*/healthz) ;;
*/api/auth/me | */api/auth/login) printf '{"data":{"csrfToken":"csrf-test"}}\n' ;;
*/api/nodes) printf '{"data":{"token":"enroll-test","node":{"id":"node-%s"}}}\n' "$RANDOM" ;;
*) printf '{"data":{}}\n' ;;
esac
EOF
printf '#!/bin/sh\nexit 1\n' >"$bin/speedtest"
printf '#!/bin/sh\necho 0123456789abcdef0123456789abcdef01234567\n' >"$bin/git"
# node records the SMOKE_URL that stg-deploy.sh hands to the smoke test.
cat >"$bin/node" <<'EOF'
#!/usr/bin/env bash
printf 'node SMOKE_URL=%s %s\n' "${SMOKE_URL:-}" "$*" >> "$FAKE_LOG_DIR/calls.log"
EOF
chmod +x "$bin"/*

# stg-deploy.sh runs from a copy of the repo layout so deploy/docker/stg.sh is a fake too.
tree="$work/tree"
mkdir -p "$tree/deploy/docker"
cp "$here/deploy/docker/stg-deploy.sh" "$here/deploy/docker/staging-endpoint.py" "$tree/deploy/docker/"
printf '#!/usr/bin/env bash\n%s\n' "$fake_logger" >"$tree/deploy/docker/stg.sh"
chmod +x "$tree/deploy/docker/stg.sh"

# new_case NAME: a fresh log and state directory for one run.
new_case() {
	case_dir="$work/$1"
	mkdir -p "$case_dir/state"
	FAKE_LOG_DIR="$case_dir"
	export FAKE_LOG_DIR
	: >"$FAKE_LOG_DIR/calls.log"
	printf 'STAGING_OWNER_EMAIL=owner@example.test\nSTAGING_OWNER_PASSWORD=test-only\n' >"$case_dir/stg.env"
	chmod 600 "$case_dir/stg.env"
}

has() { grep -qF -- "$1" "$2" || fail "$3 (expected '$1' in $2)"; }

# entrypoint [NAME=value ...]: runs the center entrypoint with fake binaries; output in $case_dir/out.txt.
entrypoint() {
	env -i PATH="$PATH" FAKE_LOG_DIR="$FAKE_LOG_DIR" STAGING_STATE_DIR="$case_dir/state" \
		SPEEDTEST_DB_HOST=127.0.0.1 SPEEDTEST_DB_PORT=5432 SPEEDTEST_DB_NAME=speedtest SPEEDTEST_DB_USER=test \
		SPEEDTEST_DB_PASSWORD=test-only STAGING_OWNER_EMAIL=owner@example.test STAGING_OWNER_PASSWORD=test-only \
		APP_KEY=test-only "$@" bash "$here/deploy/docker/entrypoint.sh" >"$case_dir/out.txt" 2>&1
}

# node_entrypoint [NAME=value ...]: runs one extra node container entrypoint.
node_entrypoint() {
	env -i PATH="$PATH" FAKE_LOG_DIR="$FAKE_LOG_DIR" STAGING_STATE_DIR="$case_dir/state" \
		NODE_NAME=VM9 CENTER_URL=http://127.0.0.1:18090 ENROLL_TOKEN=test-only "$@" \
		bash "$here/deploy/docker/node-entrypoint.sh" >"$case_dir/out.txt" 2>&1
}

# nodes_up [NAME=value ...]: runs "nodes.sh up VM1" against the fake center and docker.
nodes_up() {
	env -i PATH="$PATH" FAKE_LOG_DIR="$FAKE_LOG_DIR" STG_ENV_FILE="$case_dir/stg.env" "$@" \
		bash "$here/deploy/docker/nodes.sh" up VM1 >"$case_dir/out.txt" 2>&1
}

# deploy_conf [LINE ...]: a synthetic staging env file for stg_deploy.
deploy_conf() {
	printf 'STAGING_OWNER_EMAIL=owner@example.test\nSTAGING_OWNER_PASSWORD=test-only\n' >"$case_dir/deploy.conf"
	printf '%s\n' "$@" >>"$case_dir/deploy.conf"
}

# stg_deploy: runs the copied stg-deploy.sh with the fake stg.sh, git, curl and node.
stg_deploy() {
	env -i PATH="$PATH" FAKE_LOG_DIR="$FAKE_LOG_DIR" STG_ENV_FILE="$case_dir/deploy.conf" STG_REPORT="$case_dir/report.json" \
		bash "$tree/deploy/docker/stg-deploy.sh" >"$case_dir/out.txt" 2>&1
}

# Criterion 1: with no override every new staging node starts with a 60-minute interval.
test_default_interval_is_60() {
	new_case default
	entrypoint || fail "entrypoint failed with defaults: $(cat "$case_dir/out.txt")"
	for name in VM1 VM2 VM3; do
		has 'interval: 60m' "$case_dir/state/agents/$name/config.yaml" "$name config must be 60 minutes"
	done
	has 'interval_minutes=60, offset_minutes=0' "$FAKE_LOG_DIR/calls.log" "VM1 schedule must be 60 minutes"

	node_entrypoint || fail "node-entrypoint failed with defaults: $(cat "$case_dir/out.txt")"
	has 'interval: 60m' "$case_dir/state/config.yaml" "extra node config must be 60 minutes"

	nodes_up || fail "nodes.sh failed with defaults: $(cat "$case_dir/out.txt")"
	has 'NODE_INTERVAL=60' "$FAKE_LOG_DIR/calls.log" "extra node container must get NODE_INTERVAL=60"
	if grep -qF -- '-X PUT' "$FAKE_LOG_DIR/calls.log"; then fail "the default interval must not save a schedule on the center"; fi
}

# Criterion 1: explicit STAGING_INTERVAL_MINUTES and NODE_INTERVAL still win over the default.
test_explicit_interval_wins() {
	new_case override
	entrypoint STAGING_INTERVAL_MINUTES=15 || fail "entrypoint failed with override: $(cat "$case_dir/out.txt")"
	has 'interval: 15m' "$case_dir/state/agents/VM1/config.yaml" "staging override must reach the agent config"
	has 'interval_minutes=15, offset_minutes=0' "$FAKE_LOG_DIR/calls.log" "staging override must reach the schedule"

	node_entrypoint NODE_INTERVAL=15 || fail "node-entrypoint failed with override: $(cat "$case_dir/out.txt")"
	has 'interval: 15m' "$case_dir/state/config.yaml" "NODE_INTERVAL override must reach the agent config"

	nodes_up NODE_INTERVAL=15 || fail "nodes.sh failed with override: $(cat "$case_dir/out.txt")"
	has 'NODE_INTERVAL=15' "$FAKE_LOG_DIR/calls.log" "NODE_INTERVAL override must reach the container"
	has '"interval":15' "$FAKE_LOG_DIR/calls.log" "NODE_INTERVAL override must reach the center schedule"
}

# Criterion 2: the effective interval and offset reach both schedule tables and the agent config.
test_interval_reaches_center_and_agent() {
	new_case both-tables
	entrypoint STAGING_INTERVAL_MINUTES=45 || fail "entrypoint failed: $(cat "$case_dir/out.txt")"
	has "UPDATE schedules SET interval_minutes=45, offset_minutes=15, revision=revision+1" "$FAKE_LOG_DIR/calls.log" \
		"legacy schedules row must get the interval and offset"
	has "UPDATE engine_schedules SET interval_minutes=45, offset_minutes=15, revision=revision+1" "$FAKE_LOG_DIR/calls.log" \
		"engine_schedules row must get the interval and offset"
	has "AND engine='ookla'" "$FAKE_LOG_DIR/calls.log" "engine_schedules update must target the ookla row"
	has 'interval: 45m' "$case_dir/state/agents/VM2/config.yaml" "agent config must carry the same interval"

	new_case nodes-center
	nodes_up NODE_INTERVAL=45 || fail "nodes.sh failed: $(cat "$case_dir/out.txt")"
	has '-X PUT' "$FAKE_LOG_DIR/calls.log" "nodes.sh must save the schedule on the center"
	has '"interval":45,"offset":0' "$FAKE_LOG_DIR/calls.log" "center schedule must carry the agent interval"
}

# Criterion 3: offsets stay below the interval, so the default node set works at the 5-minute minimum.
test_offsets_valid_at_minimum_interval() {
	new_case minimum
	entrypoint STAGING_INTERVAL_MINUTES=5 || fail "default node set must start at 5 minutes: $(cat "$case_dir/out.txt")"
	offsets="$(grep -o 'offset_minutes=[0-9]*' "$FAKE_LOG_DIR/calls.log" | cut -d= -f2 | sort -u)"
	[ -n "$offsets" ] || fail "no offsets were written"
	for off in $offsets; do
		[ "$off" -lt 5 ] || fail "offset $off must be below the 5-minute interval"
	done

	new_case default-count
	entrypoint || fail "default node set must start at 60 minutes: $(cat "$case_dir/out.txt")"
	has 'offset_minutes=40' "$FAKE_LOG_DIR/calls.log" "three default nodes must be spread across the 60-minute interval"

	new_case bad-offset
	if entrypoint STAGING_INTERVAL_MINUTES=5 STAGING_NODES='VM1:0 VM2:10'; then
		fail "an offset at or above the interval must be refused"
	fi
	has 'must be below the 5-minute interval' "$case_dir/out.txt" "refusal must name the bad offset"
	if grep -q 'UPDATE' "$FAKE_LOG_DIR/calls.log"; then fail "no schedule may be written for a refused node set"; fi
}

# Review fix: values spliced into SQL or sent as JSON are validated before any write or request.
test_rejects_unsafe_settings() {
	for bad in "5' OR '1'='1" 3 2000; do
		new_case "bad-interval-$bad"
		if entrypoint STAGING_INTERVAL_MINUTES="$bad"; then fail "STAGING_INTERVAL_MINUTES=$bad must be refused"; fi
		has 'STAGING_INTERVAL_MINUTES must be' "$case_dir/out.txt" "refusal of $bad must name the setting"
		if grep -q 'UPDATE' "$FAKE_LOG_DIR/calls.log"; then fail "nothing may be written for STAGING_INTERVAL_MINUTES=$bad"; fi
	done

	new_case bad-engine
	if entrypoint STAGING_ENGINE="ookla'; DROP"; then fail "an unknown STAGING_ENGINE must be refused"; fi
	if grep -q 'UPDATE' "$FAKE_LOG_DIR/calls.log"; then fail "nothing may be written for an unknown engine"; fi

	new_case bad-node-interval
	if nodes_up NODE_INTERVAL="5; rm -rf /"; then fail "a non-numeric NODE_INTERVAL must be refused"; fi
	has 'NODE_INTERVAL must be a whole number' "$case_dir/out.txt" "refusal must name NODE_INTERVAL"
	if grep -qF -- 'docker run' "$FAKE_LOG_DIR/calls.log"; then fail "no container may start for a refused NODE_INTERVAL"; fi

	new_case bad-expected
	if nodes_up EXPECTED_DOWN=abc; then fail "a non-numeric EXPECTED_DOWN must abort before the node is created"; fi
	if grep -qF -- '-X POST http://127.0.0.1:18090/api/nodes -H' "$FAKE_LOG_DIR/calls.log"; then fail "no node may be created from a bad request body"; fi
}

# AC4: new nodes must use the requested CLI and update the seeded row.
test_engine_profile() {
 new_case missing-cli
 if entrypoint STAGING_ENGINE=librespeed SPEEDTEST_LIBRESPEED_BINARY="$bin/missing"; then fail "missing LibreSpeed accepted"; fi
 if node_entrypoint NODE_ENGINE=librespeed SPEEDTEST_LIBRESPEED_BINARY="$bin/missing"; then fail "missing node CLI accepted"; fi
 has 'Missing librespeed executable' "$case_dir/out.txt" "missing CLI must offer a remedy"
 [ ! -s "$FAKE_LOG_DIR/calls.log" ] || fail "missing CLI made requests before rejection"
 new_case custom-cli
 entrypoint STAGING_ENGINE=librespeed SPEEDTEST_LIBRESPEED_BINARY="$bin/speedtest" || fail "explicit LibreSpeed CLI not supported"
 has "engine='librespeed' WHERE node_id=" "$FAKE_LOG_DIR/calls.log" "requested engine must replace the default"
 has "AND engine='ookla'" "$FAKE_LOG_DIR/calls.log" "new schedule must target the seed"
 has "primary_engine='librespeed'" "$FAKE_LOG_DIR/calls.log" "primary must match"
}

test_AC1_seed_password_before_listener() {
 new_case ac1
 entrypoint || fail "AC1 entrypoint failed"
 has 'seed-admin --password-env STAGING_OWNER_PASSWORD' "$FAKE_LOG_DIR/calls.log" "AC1 must seed from environment before starting"
 seed_line="$(grep -n '^speedtest-center seed-admin ' "$FAKE_LOG_DIR/calls.log" | head -n1 | cut -d: -f1 || true)"
 serve_line="$(grep -n '^speedtest-center ' "$FAKE_LOG_DIR/calls.log" | grep -v 'seed-admin' | head -n1 | cut -d: -f1 || true)"
 [ -n "$seed_line" ] || fail "AC1 seed-admin was not called"
 [ -n "$serve_line" ] || fail "AC1 center listener was not started"
 [ "$seed_line" -lt "$serve_line" ] || fail "AC1 seed-admin (line $seed_line) must run before the center listener (line $serve_line)"
 printf 'ok: AC1 seed-admin runs before center serve\n'
}

test_AC2_bind_address() {
 new_case ac2
 entrypoint || fail "AC2 entrypoint failed"
 has 'bound address 127.0.0.1:18090' "$case_dir/out.txt" "AC2 default bind must be reported"
 new_case ac2_override
 entrypoint STAGING_BIND=0.0.0.0 || fail "AC2 override failed"
 has 'bound address 0.0.0.0:18090' "$case_dir/out.txt" "AC2 explicit bind must be reported"
 printf 'ok: AC2 default and explicit bind addresses\n'
}

test_AC3_smoke_uses_environment_without_printing_password() {
 new_case ac3
 entrypoint || fail "AC3 entrypoint failed"
 has 'running: center' "$case_dir/out.txt" "AC3 smoke steps must complete"
 if grep -qF 'setting the owner password' "$case_dir/out.txt"; then fail "AC3 must sign in directly"; fi
 if grep -qF 'test-only' "$case_dir/out.txt"; then fail "AC3 output contains password"; fi
 if grep -qF '/api/auth/password' "$FAKE_LOG_DIR/calls.log"; then fail "AC3 must not change password over HTTP"; fi
 printf 'ok: AC3 smoke output is sanitized\n'
}

# JOOST-193: the center listens on the configured bind; health, readiness, smoke and agents use the matching endpoint.
test_bind_endpoints() {
	for spec in '|127.0.0.1|127.0.0.1:18090' '0.0.0.0|127.0.0.1|0.0.0.0:18090' '192.0.2.10|192.0.2.10|192.0.2.10:18090' \
		'::|[::1]|[::]:18090' '2001:db8::10|[2001:db8::10]|[2001:db8::10]:18090'; do
		IFS='|' read -r bind host addr <<<"$spec"
		new_case "bind-${bind:-default}"
		entrypoint STAGING_BIND="$bind" || fail "entrypoint failed for bind '$bind': $(cat "$case_dir/out.txt")"
		has "center-addr $addr" "$FAKE_LOG_DIR/calls.log" "the center must listen on $addr"
		has "curl -fsS http://$host:18090/healthz" "$FAKE_LOG_DIR/calls.log" "health must use $host"
		has "--center http://$host:18090 " "$FAKE_LOG_DIR/calls.log" "enrollment must use $host"
		has "agent-center http://$host:18090" "$FAKE_LOG_DIR/calls.log" "agents must use $host"
		has "bound address $addr" "$case_dir/out.txt" "entrypoint must log the bind after readiness"

		deploy_conf "STAGING_BIND=$bind"
		stg_deploy || fail "stg-deploy failed for bind '$bind': $(cat "$case_dir/out.txt")"
		has "curl -fs -o /dev/null http://$host:18090/readyz" "$FAKE_LOG_DIR/calls.log" "readiness must use $host"
		has "node SMOKE_URL=http://$host:18090 scripts/staging-smoke.mjs" "$FAKE_LOG_DIR/calls.log" "SMOKE_URL must use $host"
		has "\"local_url\": \"http://$host:18090\"" "$case_dir/report.json" "report must carry the endpoint"
		has "bound address $addr" "$case_dir/out.txt" "stg-deploy must log the bind after readiness"
	done
	printf 'ok: bind endpoints for loopback, wildcard and explicit addresses\n'
}

# JOOST-193: anything but a port number and a literal IP is refused before any process or request.
test_rejects_unsafe_bind() {
	n=0
	for bad in '1:2' '1:2:3:4:5:6:7:8:9' '1::2::3' ':::1' '12345::1' '2001:db8::g' 'http://[::1]' '::1/128' evil.example '127.0.0.1@evil.example' '127.0.0.1:80' '127.0.0.1/x' 256.1.1.1 01.2.3.4 1.2.3 'fe80::1%eth0' '[::1]'; do
		n=$((n + 1))
		new_case "bad-bind-$n"
		if entrypoint STAGING_BIND="$bad"; then fail "STAGING_BIND=$bad must be refused"; fi
		has 'STAGING_BIND must be' "$case_dir/out.txt" "refusal of $bad must name the setting"
		[ ! -s "$FAKE_LOG_DIR/calls.log" ] || fail "nothing may run for STAGING_BIND=$bad"
		deploy_conf "STAGING_BIND=$bad"
		if stg_deploy; then fail "stg-deploy must refuse STAGING_BIND=$bad"; fi
		has 'STAGING_BIND must be' "$case_dir/out.txt" "stg-deploy refusal of $bad must name the setting"
		[ ! -s "$FAKE_LOG_DIR/calls.log" ] || fail "stg-deploy may not redeploy or request for STAGING_BIND=$bad"
	done
	new_case bad-port
	if entrypoint STAGING_PORT='80@evil.example'; then fail "a non-numeric STAGING_PORT must be refused"; fi
	has 'STAGING_PORT must be' "$case_dir/out.txt" "refusal must name STAGING_PORT"
	[ ! -s "$FAKE_LOG_DIR/calls.log" ] || fail "nothing may run for a bad STAGING_PORT"
	for bad in 0 65536 080 1.5; do
		deploy_conf "STAGING_PORT=$bad"
		if stg_deploy; then fail "stg-deploy must refuse STAGING_PORT=$bad"; fi
		has 'STAGING_PORT must be' "$case_dir/out.txt" "stg-deploy refusal of port $bad must name the setting"
		[ ! -s "$FAKE_LOG_DIR/calls.log" ] || fail "stg-deploy may not redeploy or request for STAGING_PORT=$bad"
	done
	printf 'ok: unsafe bind and port refused\n'
}

# JOOST-193: under set -e a failed seed-admin stops the entrypoint before the center listens.
test_seed_failure_blocks_listener() {
	new_case seed-fail
	if entrypoint FAKE_SEED_FAIL=1; then fail "a failed seed-admin must stop the entrypoint"; fi
	has 'seed-admin --password-env STAGING_OWNER_PASSWORD' "$FAKE_LOG_DIR/calls.log" "seed-admin must have been tried"
	if grep -q '^center-addr ' "$FAKE_LOG_DIR/calls.log"; then fail "the center must not start after a failed seed-admin"; fi
	if grep -qF '/healthz' "$FAKE_LOG_DIR/calls.log"; then fail "no health check may run after a failed seed-admin"; fi
	printf 'ok: seed failure prevents server launch\n'
}

test_default_interval_is_60
test_explicit_interval_wins
test_interval_reaches_center_and_agent
test_offsets_valid_at_minimum_interval
test_rejects_unsafe_settings
test_engine_profile
test_AC1_seed_password_before_listener
test_AC2_bind_address
test_AC3_smoke_uses_environment_without_printing_password
test_bind_endpoints
test_rejects_unsafe_bind
test_seed_failure_blocks_listener
printf 'docker staging tests: 12 passed\n'
