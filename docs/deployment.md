# Deployment

How to install and run the command center permanently as a systemd user
service, and how to operate it day to day: environment, migrations, upgrade,
rollback, backup and health checks.

This runbook documents the commands; it does **not** run them. Deployment to
staging and release to production are owner decisions (see
[Environment flow](#environment-flow)). No production step is performed here.

For how the parts fit together, read [architecture.md](architecture.md); for
the full configuration reference, [.env.example](../.env.example) and
[development.md](development.md); for the migration runner and schema,
[migrations/README.md](../migrations/README.md).

## What is deployed

Two small binaries built from this module (`github.com/jooservices/speedtest`,
Go 1.27, native on the Dev Workspaces VM):

| Binary | Source | Purpose |
| --- | --- | --- |
| `speedtest-center` | `./cmd/center` | The command center: serves the embedded web UI, the product API and the health endpoints. |
| `speedtest-migrate` | `./internal/center/db/cmd/migrate` | Applies and rolls back the embedded PostgreSQL migrations. |

The center never applies migrations at startup, so a deploy is: build the new
binaries, run `speedtest-migrate up`, then restart the service.

## Environment flow

The Workspaces rules keep real data safe while work keeps running when the Mac
is shut down:

| Machine | Role | Branch |
| --- | --- | --- |
| macOS | interactive development | `develop` |
| Windows WSL | primary workstation; also **staging**; always online | `develop` |
| ESXi | live production | `master` |

Flow: `develop` → verify on staging (WSL) → merge into `master` → release to
ESXi. The owner decides when to deploy to staging and when to release; the AI
reports results and never decides either. This runbook never runs a production
step, and the deployed unit below is a per-user service on the target machine,
not a statement about production.

## Prerequisites

- Go 1.27 or later (native on the Dev Workspaces VM).
- A systemd user session (`systemctl --user`).
- PostgreSQL, the shared Workspaces service, reachable at the address in `.env`.
- A reverse proxy (nginx in the example) to terminate TLS in front of the
  center, which speaks plain HTTP on loopback.

## Install

Everything lives under one release directory so the service and migrations
always read the same `.env`:

```bash
# 1. Lay out the release directory.
install -d ~/.local/opt/speedtest-center

# 2. Build both binaries straight into it from a clean checkout.
go build -o ~/.local/opt/speedtest-center/speedtest-center ./cmd/center
go build -o ~/.local/opt/speedtest-center/speedtest-migrate ./internal/center/db/cmd/migrate

# 3. Create the environment file from the template (see Environment below).
cp .env.example ~/.local/opt/speedtest-center/.env
chmod 600 ~/.local/opt/speedtest-center/.env
# edit it: set SPEEDTEST_DB_*, SPEEDTEST_HTTP_ADDR, SPEEDTEST_UI_DIR and APP_ENV=production, and a
# 32-byte APP_KEY (without it the center cannot issue node tokens or store integration secrets):
#   echo "APP_KEY=$(openssl rand -base64 32)" >> ~/.local/opt/speedtest-center/.env
# Keep a copy of APP_KEY somewhere safe and separate from the database backups.

# 3b. Apply the schema and create the owner account (production never seeds a default password).
cd ~/.local/opt/speedtest-center && ./speedtest-migrate up
printf '%s\n' 'choose-a-long-unique-passphrase' > /dev/shm/owner-pw && chmod 600 /dev/shm/owner-pw
SPEEDTEST_OWNER_EMAIL=you@example.com ./speedtest-center create-owner < /dev/shm/owner-pw; shred -u /dev/shm/owner-pw
# (prompt-free alternative: type the passphrase on one line after `create-owner`, then press Ctrl-D)
# Forgotten password later: same pattern with `reset-owner-password` (sets a new password, ends the account's sessions, and revokes its active API access tokens).
# Lost authenticator and recovery codes: `./speedtest-center disable-2fa` (see operations.md > Two-factor sign-in).

# 4. Install and enable the user service.
mkdir -p ~/.config/systemd/user
install -m 644 deploy/speedtest-center.service ~/.config/systemd/user/speedtest-center.service
systemctl --user daemon-reload
systemctl --user enable --now speedtest-center

# 5. Verify it is up.
systemctl --user status speedtest-center
curl -sS http://127.0.0.1:8080/healthz
```

`deploy/speedtest-center.service` is the unit; `deploy/speedtest-center.nginx.conf`
is the reverse-proxy example. Both are templates — adjust the paths, hostname
and certificates for the target machine.

## Measured installation resources

### Fresh Speedtest native application footprint for 0.0.0-dev+56590c66

The fixture ran on an Ubuntu 24.04.5 LTS development VM with
Linux 6.8.0-155-generic, systemd 255, eight logical CPUs and MemTotal
32,866,096 KiB (~31.34 GiB) on ext4, with Go 1.27.3 and PostgreSQL 18.7.
The runtime SHA is 56590c661c3d86facd201f6a3e67f023e74d40c0. The pre-install inventory found the Speedtest Center and Agent
units, binaries, account, data paths and loopback port 8080 unused. This was an
existing development VM with an established OS. The native application install
began with fresh application state and a separate owned PostgreSQL database.

The Center used the unchanged documented user unit, release directory and
loopback port. A local TLS reverse proxy kept production-mode owner
authentication enabled. The published installer verified and installed the candidate
Agent, unit and LibreSpeed v1.0.14 inside its documented scratch root. For
sampling, real native Agent system units used the same candidate binary with
distinct fixture directories on the same machine, the existing unprivileged
fixture UID and no privileged self-update step. The test used the repository
fake Ookla engine. The installer prerequisites and resource figures here cover
a prepared Ubuntu host and loopback. Both configurations used a 200 Mbps
down and 50 Mbps up plan. 200/50 is the configured plan, not achieved
throughput. The stock Agent installation was
verified separately below.

Reciprocal means impairing the opposite agent position across the pair of
repeats.

| Observation per repeat | One link, two repeats | Two links, two reciprocal repeats |
| --- | ---: | ---: |
| Configured schedule | 60 min, offset 0 | 30 min, offset 0 |
| Center idle CPU, % of one core | 0.1 | 0.1–0.301 |
| Center idle peak RSS, KiB | 52,180–52,376 | 31,484–31,684 |
| Center active CPU, % of one core | 1.333–1.363 | 2.197–2.345 |
| Center active peak RSS, KiB | 52,256–53,676 | 31,556–31,684 |
| Agent idle CPU, % of one core | 0.0–0.1 | 0.0–0.1 |
| Agent idle peak RSS, KiB | 16,892–17,128 | 16,872–17,132 |
| Agent active CPU, % of one core | 0.205–0.21 | 0.105–0.209 |
| Agent active peak RSS, KiB | 17,392–17,568 | 17,272–17,720 |
| Center release allocation, before → after, B | 50,925,568 → 50,925,568 | 50,925,568 → 50,925,568 |
| Agent scratch install, before → after, B | 23,478,272 → 23,478,272 | 23,478,272 → 23,478,272 |
| Second Agent state directory, before → after, B | none | 69,632 → 69,632 |
| PostgreSQL database, before → after, B | 11,286,207–11,491,007 → 11,491,007 | 11,491,007 → 11,491,007–11,605,695 |
| Results relation and indexes, before → after, B | 98,304–172,032 → 172,032 | 172,032 → 172,032–212,992 |
| Active sample duration, s | 9.537–9.751 | 9.56–9.807 |
| Expected and inserted rows | 1 of 1 | 2 of 2 |
| Observed transferred HTTP bodies, B | 1,705 | 3,405 |
| Synthetic script output counters, down + up, B | 8,000,000 + 3,750,000 | 308,000,000 + 191,250,000 |
| WAN measurement, B | 0 | 0 |

Four native repeats:

| Repeat | Active sample duration, s | PostgreSQL database before → after, B | Results relation and indexes before → after, B | Matching HTTP and inserted rows | Actual HTTP body, B |
| --- | ---: | ---: | ---: | ---: | ---: |
| A impaired | 9.537 | 11,286,207 → 11,491,007 | 98,304 → 172,032 | 1/1 | 1,705 |
| C impaired | 9.751 | 11,491,007 → 11,491,007 | 172,032 → 172,032 | 1/1 | 1,705 |
| D/E, D impaired | 9.560 | 11,491,007 → 11,491,007 | 172,032 → 172,032 | 2/2 | 3,405 |
| F/G, G impaired | 9.807 | 11,491,007 → 11,605,695 | 172,032 → 212,992 | 2/2 | 3,405 |

Observation window: 2026-12-29T09:45:39Z through 2026-12-29T09:50:09Z.

Each bounded manual repeat exercised the real agent, center ingestion and
PostgreSQL persistence. Each agent acknowledged its configured interval and
offset. This run used manual triggers between schedule boundaries. Six unique
accepted HTTP IDs matched the inserted PostgreSQL rows, with no missing or
extra rows. Native does not establish command-ID matching; QEMU separately does.
The historical shared-kernel stock install and QEMU IDs are from distinct runs.
The fixture stored no retention override, so the candidate used its default
retention of 365 days. The database migration seeded notification quiet hours of 23:00–07:00 in
`Asia/Bangkok`, with critical alerts allowed to bypass quiet hours. The fixture
had no external notification destination or delivery transport configured.
External notification delivery and retention execution were outside the short
measurement windows.

CPU and RSS values are sampled processes. CPU uses the kernel's CPU tick
resolution. RSS is the maximum within each window and excludes subprocesses.
The Center MainPID was identical and NRestarts=0 in all four repeats. The
cause of the lower two-link RSS is unverified. The sample establishes no
effect attributable to link count. Agent scratch install allocation is
23,478,272 → 23,478,272 bytes for both profiles and includes the Agent and
LibreSpeed executables. The second Agent state directory is 69,632 → 69,632
bytes for both reciprocal repeats only. The second executable is outside that
directory. The four repeats shared one initially empty, freshly migrated
database. Observed transferred HTTP bodies are separate from synthetic script
output counters and from explicit WAN measurement bytes = 0. The observed
HTTP body counter excludes HTTP headers, responses and transport overhead.
A guaranteed minimum, capacity ceiling and long-term storage forecast require
additional evidence.

### Stock Agent installation reproduction

The same native Center setup served the stock public installer. Six fresh
Ubuntu 24.04.5 Agent roots booted independent systemd managers in Docker on the
same development VM. The installer created the standard `speedtest-agent` account,
installed and checksummed the service and the pinned LibreSpeed v1.0.14 package,
wrote the credential with mode `0600`, and enabled the unchanged service at its
documented paths. The Agent reported both installed engines. Its synthetic
Ookla binary was configured through a systemd drop-in. The isolated bridge had
no default route in the Agent roots.

The stock service persisted 1 of 1 expected rows in each one-link repeat and
2 of 2 in each reciprocal two-link repeat. The configured 60-minute and
30-minute schedules used offset zero. The persisted result IDs matched
those recorded by all six terminal commands, with no unexplained missing rows, service restarts or
container OOM kills. The standard uninstall removed each stock service,
account and application paths. The Docker roots shared the host kernel and
storage. The resource table uses the separate native host observations above.

### Independent clean-host witness

Fresh Ubuntu 24.04.5 QEMU guests with independent kernels and systemd 255 ran
runtime candidate 56590c661c3d86facd201f6a3e67f023e74d40c0. Before install the
guests had no stock paths or account and no IPv4 or IPv6 default routes. The
primary guest used the unchanged documented loopback Center user unit and a
stock Agent. Two-link runs used a simultaneous stock Agent at the default
paths in a separate guest. PostgreSQL was isolated and TLS was
certificate-verified.

Two 60-minute offset-zero one-link repeats each reconciled 1 expected command
result, accepted HTTP ID and stored result (9.995 and 10.263 s; 1705 actual
HTTP request-body bytes each). Two reciprocal 30-minute offset-zero two-link
repeats each reconciled 2 (10.384 and 10.192 s; 3405 bytes each). There were
six unique IDs in total, zero unexplained missing or extra rows, and zero
stock service restarts. Six standard uninstalls were verified. The fixture
was removed.

The engine was synthetic, with zero WAN measurement bytes. The total of 10220
bytes counts JSON request bodies only. Retention was 365 days. Quiet hours
were 23:00–07:00 Asia/Bangkok with critical bypass, and no external
notification was delivered. Triggers were bounded and manual. This QEMU
functional witness does not supply the native resource observations, a
capacity forecast, or production load evidence.

## Environment

The binaries read configuration from environment variables only; there is no
automatic `.env` loader in the server. The systemd unit loads the environment
file with `EnvironmentFile=`, and `speedtest-migrate` loads the same file from
its current directory, so keep the file at
`~/.local/opt/speedtest-center/.env`.

Every variable is documented with its default in `.env.example`. The center
uses these:

| Variable | Default | Purpose |
| --- | --- | --- |
| `SPEEDTEST_HTTP_ADDR` | `127.0.0.1:8080` | Listen address for the web UI and API. |
| `SPEEDTEST_UI_DIR` | *(empty)* | Serve `ui/` from disk instead of the embedded UI. |
| `SPEEDTEST_DB_HOST` | `127.0.0.1` | PostgreSQL host. |
| `SPEEDTEST_DB_PORT` | `5432` | PostgreSQL port. |
| `SPEEDTEST_DB_NAME` | `speedtest` | Database name. |
| `SPEEDTEST_DB_USER` | `speedtest` | Database user. |
| `SPEEDTEST_DB_PASSWORD` | *(none)* | Required for a real connection; never commit it. |
| `SPEEDTEST_DB_SSLMODE` | `disable` | One of `disable`, `allow`, `prefer`, `require`, `verify-ca`, `verify-full`. |

`SPEEDTEST_DB_PASSWORD` has no default; set it before connecting to a real
database. The `.env` file must be mode `0600` and is git-ignored. Never commit,
print or log a secret, and never hard-code a service address: point
`SPEEDTEST_DB_*` at the shared Workspaces service, not at a specific machine.

systemd's `EnvironmentFile=` parser is stricter than a shell: values are taken
literally with no shell quoting. Keep the file as plain `KEY=value` lines; if a
password contains `#`, spaces or `$`, prefer characters that survive both
systemd and `godotenv` parsing, or feed the value through a drop-in rather than
the shared file.

## Migrations

Run migrations from the release directory so `speedtest-migrate` finds `.env`:

```bash
cd ~/.local/opt/speedtest-center
./speedtest-migrate up        # apply all pending versions; repeated up is a no-op
./speedtest-migrate down      # roll back exactly the latest applied version
```

From a source checkout, `make migrate` and `make migrate-down` are equivalent.
Before migrating a database that matters, verify the target with the Workspaces
safety helper and never run development migrations against the live `speedtest`
database — see [migrations/README.md](../migrations/README.md). Version 1
rollback deletes all application tables, so take a backup first
(see [Backup and restore](#backup-and-restore)).

## Upgrade

A new release ships new binaries and, when the schema changes, new migrations.
Do it in this order, from a clean checkout of the new code:

```bash
# 1. From a clean checkout of the new code, build the new binaries.
go build -o ~/.local/opt/speedtest-center/speedtest-center.new ./cmd/center
go build -o ~/.local/opt/speedtest-center/speedtest-migrate.new ./internal/center/db/cmd/migrate

# 2. Keep the current binary for rollback, then swap in the new ones.
cd ~/.local/opt/speedtest-center
cp speedtest-center speedtest-center.previous
mv speedtest-center.new speedtest-center
mv speedtest-migrate.new speedtest-migrate

# 3. Apply new migrations (no-op when none exist).
./speedtest-migrate up

# 4. Restart the service on the new binary.
systemctl --user restart speedtest-center
systemctl --user status speedtest-center
```

Keep `speedtest-center.previous` until the new version is verified on staging
and released.

## Rollback

Restore the previous binary and roll the schema back one version at a time:

```bash
cd ~/.local/opt/speedtest-center
cp speedtest-center speedtest-center.broken      # preserve the failing build
cp speedtest-center.previous speedtest-center
./speedtest-migrate down                         # one version at a time, backup first
systemctl --user restart speedtest-center
systemctl --user status speedtest-center
```

Rollback is only safe against the same migration versions the code expects; do
not mix a newer binary with an older schema or vice versa. Rehearse a restore
on an isolated database before a production rollback.

## Backup and restore

Back up the database before every migration and on a schedule. The dump goes to
a file outside the release directory; it contains live data and must be kept as
private as the `.env`:

```bash
set -a; . ~/.local/opt/speedtest-center/.env; set +a   # quote values with shell-special characters
export PGPASSWORD="$SPEEDTEST_DB_PASSWORD"
pg_dump \
  --host="$SPEEDTEST_DB_HOST" --port="$SPEEDTEST_DB_PORT" \
  --username="$SPEEDTEST_DB_USER" --dbname="$SPEEDTEST_DB_NAME" \
  --format=custom --file="speedtest-$(date +%F).dump"
unset PGPASSWORD
```

### Rehearse a restore (always first)

A rehearsal restores into an explicitly named scratch database, never the live
one. The commands below take no database name from `.env` on purpose:

```bash
set -a; . ~/.local/opt/speedtest-center/.env; set +a
export PGPASSWORD="$SPEEDTEST_DB_PASSWORD"
RESTORE_DB=speedtest_restore_check          # scratch name, must differ from the live database
[ "$RESTORE_DB" != "$SPEEDTEST_DB_NAME" ] || { echo "refusing: same as live database"; exit 1; }
createdb --host="$SPEEDTEST_DB_HOST" --port="$SPEEDTEST_DB_PORT" --username="$SPEEDTEST_DB_USER" "$RESTORE_DB"
pg_restore --host="$SPEEDTEST_DB_HOST" --port="$SPEEDTEST_DB_PORT" --username="$SPEEDTEST_DB_USER" \
  --dbname="$RESTORE_DB" --no-owner speedtest-YYYY-MM-DD.dump
# inspect, then clean up
dropdb --host="$SPEEDTEST_DB_HOST" --port="$SPEEDTEST_DB_PORT" --username="$SPEEDTEST_DB_USER" "$RESTORE_DB"
unset PGPASSWORD
```

### Restore the live database (operator-authorised, destructive)

Only when the operator has decided to replace live data. Stop the service first
and type the target database name yourself; nothing here defaults to the value
in `.env`:

```bash
systemctl --user stop speedtest-center
set -a; . ~/.local/opt/speedtest-center/.env; set +a
export PGPASSWORD="$SPEEDTEST_DB_PASSWORD"
TARGET_DB=                                   # type the exact database name to replace
[ -n "$TARGET_DB" ] || { echo "set TARGET_DB explicitly"; exit 1; }
pg_restore --host="$SPEEDTEST_DB_HOST" --port="$SPEEDTEST_DB_PORT" --username="$SPEEDTEST_DB_USER" \
  --dbname="$TARGET_DB" --clean --if-exists --no-owner speedtest-YYYY-MM-DD.dump
unset PGPASSWORD
systemctl --user start speedtest-center
```

The password is passed through the `PGPASSWORD` environment variable, never on
the command line, and is cleared afterwards.

## Health checks

The center exposes two loopback endpoints and writes structured JSON logs to the
journal:

| Check | Command | Healthy |
| --- | --- | --- |
| Process | `curl -sS http://127.0.0.1:8080/healthz` | `200` and `{"status":"ok"}` |
| Readiness | `curl -sS http://127.0.0.1:8080/readyz` | `200` and `{"status":"ok","database":"ok"}` |
| Service | `systemctl --user status speedtest-center` | `active (running)` |
| Logs | `journalctl --user -u speedtest-center -f` | no `ERROR` entries |

`/healthz` reports the process is alive. `/readyz` reports the database as
`not configured` until a connection pool is wired in, then `ok`/`unavailable`
based on a live ping. Do not publish `/healthz` and `/readyz` to the whole internet:
the proxy example allows them only from the monitoring source (edit the `allow`
address); everything else gets 403.

The center currently trusts the reverse proxy for the client address (rate
limits and logs use `X-Forwarded-For`/`X-Real-IP`), so only the proxy may reach
`127.0.0.1:8080`: keep `SPEEDTEST_HTTP_ADDR` on loopback and allow no other
route to that port.

## Reverse proxy

The center serves plain HTTP on `SPEEDTEST_HTTP_ADDR` and must not be exposed
directly. `deploy/speedtest-center.nginx.conf` is an nginx example that
terminates TLS (TLS 1.2/1.3 only), sends HSTS and the security headers, limits
request bodies, forwards the host and client address headers, serves the
installer progress stream (server-sent events) unbuffered, restricts the health
endpoints, and redirects plain HTTP to HTTPS. Adapt the `server_name`, certificate paths and upstream
address, then health-check through the proxy:

```bash
curl -sS https://speedtest.example.com/healthz
```

## Staging center bind and owner password

The Docker staging center binds to `127.0.0.1` by default and serves plain HTTP without TLS. Set `STAGING_BIND` explicitly in the staging environment file to listen on another interface. The value must be a literal IPv4 or IPv6 address without brackets, zone, port or path. For a wildcard bind (`0.0.0.0` or `::`), local clients connect through the matching loopback address (`127.0.0.1` or `::1`). The staging deploy script requires `python3` on the host to validate the bind address and port. The deploy logs the configured bind address after the center becomes healthy. `STAGING_OWNER_EMAIL` must match the documented default administrator email. `STAGING_OWNER_PASSWORD` must satisfy the password policy and differ from the documented default password. The entrypoint seeds the owner with this password before starting the listener and signs in with it for its smoke steps. On restart an existing custom password is preserved, so it must match the environment for the smoke steps to pass. When an existing owner still has the legacy default password, the entrypoint replaces it and revokes that owner's sessions and API tokens before the listener starts.

## Extra node containers ("VMs") on the staging host

`deploy/docker/nodes.sh` starts extra agent-only containers that report to the running staging center, to rehearse
many nodes without more machines:

```bash
sg docker -c "deploy/docker/nodes.sh up dock-a dock-b"   # creates the nodes through the owner API and starts one container each
sg docker -c "deploy/docker/nodes.sh list"
sg docker -c "deploy/docker/nodes.sh down dock-a"        # stop; "forget dock-a" also removes the node from the center
```

Each container has its own volume and configuration and knows only its own name and the center address. They
share the host's uplink, so their speeds compete; use real machines (install wizard, `docs/ssh-installer.md`) for
the multi-connection acceptance. Bridge-per-node networking (`NODE_NETWORK=bridge`) needs a firewall that lets
containers reach the host's center port; on the dev VM that path is closed, so the default is host networking.
`scripts/test-netpath-namespace.sh` can run in a throwaway container with `--cap-add NET_ADMIN --cap-add SYS_ADMIN`
and unconfined seccomp/AppArmor (it passed that way on 2026-11-04).

## APP_KEY rotation maintenance

Changing APP_KEY alone makes stored integration secrets and idempotency responses
unreadable. Follow [the offline rotation procedure](operations.md#rotate-app_key):
stop all center instances, back up and verify the database and OLD key separately,
run `speedtest-center rotate-app-key` with OLD/NEW via protected stdin or environment,
then update the private APP_KEY and restart only after verified commit. No schema
migration or agent re-enrollment is required. Preserve OLD for pre-rotation dumps;
a restore must use the matching key. On failure keep writers stopped until the
transaction outcome is known; do not restart with a guessed key.

Finish queued/running SSH installations before stopping the center for key rotation.
The command refuses active jobs and atomically clears APP_KEY-HMAC installer
idempotency records, reporting their count. Pre-rotation installation retries are
new requests without replay; node/alert ciphertext replays remain valid. See the
operations runbook for backup, failure recovery and retry semantics.

## Production (speedtest.jooservices.com)

Earlier deployment instructions listed speedtest.soulevil.com. Use the current public host shown below.

### Verified state

| Item | Observation | Read (UTC) |
| --- | --- | --- |
| Public host | On `speedtest.jooservices.com`, `/healthz` and `/readyz` answered 200. `/metrics` answered 404. | 2026-12-24T12:54:57Z |
| Runtime container | status `running`, image tag `v1.1.0`, started 2026-12-15T20:02Z | 2026-12-24T12:40:59Z |
| Build identity | The container inspection confirmed the image tag. Build revision and digest remain unverified. | 2026-12-24T12:40:59Z |
| OpenObserve (default) | Observed default-tenant list returned 0 alert entries; the empty response could not verify any route. | 2026-12-24T03:50:26Z |
| Prometheus discovery | 19 alert groups with 183 rules. The Speedtest match returned zero rules. | 2026-12-24T11:09:11Z |

Alert routing, delivery and scrape coverage require verification in an approved monitoring environment.

### Layout (documented in the repository)

The repository documents the following deployment layout. The table above records dated runtime observations.

| Part | Where |
| --- | --- |
| Command center | container `speedtest-center` on the monitor VM, host network, port `18090`, `--restart unless-stopped` |
| Settings | `/etc/speedtest/center.env` on that VM (root, mode 0600): `SPEEDTEST_DB_*`, `APP_KEY`, `SPEEDTEST_TRUSTED_PROXY_CIDRS` (the edge proxy), `SPEEDTEST_PUBLIC_URL` |
| Database | dedicated `speedtest` database and role on the shared PostgreSQL, `sslmode=require` |
| Agent downloads | The verified immutable generation under `/opt/speedtest/releases/<id>` is mounted read-only into the container. It contains the two agent binaries, systemd unit, release manifest (`release.json`), and checksums. The generation matches the Center image package shipped with it. |
| Edge | HAProxy on gatekeeper: vhost for the public host, backend `speedtest-web`, health check `/readyz`, `/metrics` answers 404; Let's Encrypt certificate renewed by certbot with the standard deploy hook |
| Error tracking | Sentry project `speedtest`; the DSN is in `center.env` (`SPEEDTEST_SENTRY_DSN`, environment `production`) |
| Geolocation | DB-IP Lite City and ASN databases in `/opt/speedtest/geoip` (CC BY 4.0, attribution: IP Geolocation by DB-IP). The center refreshes them with its built-in monthly updater (see docs/geolocation.md); `prod.sh` gives the container user write access to that directory |
| Logs and metrics | `speedtest-vector` and `speedtest-probe` containers on the monitor VM (files in `/opt/speedtest/observability`, settings in `vector.env`, root 0600) ship the center logs (stream `speedtest_logs`), its `/metrics` and the uptime probe to OpenObserve with a dedicated account. The `Speedtest overview` dashboard is created by `provision_openobserve.py --apply --dashboard-only` |

### Monitoring configuration and observed state

- **Manifest.** The checked-in OpenObserve manifest defines 14 alert rules. The dated default-tenant list returned no alert entries. This read could not verify routing.
- **System rules.** The dated Prometheus discovery found zero rules matching Speedtest across the returned groups. The monitor operator owns verification of system rule provisioning and receiver delivery.
- **Product alerts.** Speedtest evaluates product alerts and dispatches them through the enabled channels in Settings > Notifications. System rule delivery is configured separately in the approved monitoring environment.
- **Pending decision.** The owner decision on the production monitor plane is open in JOOST-190. Use the dated observations when triaging current monitoring coverage.

See [Monitoring](operations.md#monitoring) for the full alert and runbook mapping.

### Signals and thresholds

| Signal | Source | Threshold | Scope |
| --- | --- | --- | --- |
| Center readiness | public `/readyz` and the internal center probe | HTTP 200 indicates readiness. Check an absent response separately from an HTTP error. | command center |
| Built-in node offline alert | node status in the center | latest eligible observation plus 3 schedule intervals | enabled scheduled nodes |
| `speedtest_nodes_offline` | exporter | no heartbeat for 5 minutes by default (collector `OfflineAfter`) | enabled nodes |
| `speedtest_last_result_age_seconds` | exporter, rule `speedtest-no-results` | `> 7200` seconds | fleet-wide newest result; `-1` when no sample |

The built-in alert and the exporter metric use different clocks (schedule intervals and heartbeat) and can disagree for the same node. The [exporter collector](../internal/center/metrics/metrics.go) defines the default and the empty-data sentinel. The [monitoring manifest](../deploy/observability/provision_openobserve.py) defines the fleet rule.

The baseline query is `speedtest_last_result_age_seconds > 7200`. The value `-1` is below 7200, so a fleet with no stored result never matches it. To verify:

1. Read `speedtest_last_result_age_seconds` and cross-check `speedtest_results_total`. A value of `-1` with 0 results means the results table is currently empty. Check retention and ingestion history to determine whether earlier results were removed or no result has arrived yet.
2. For empty-fleet triage, compare the stored-result count and enabled-node metric, then inspect the configured schedules.
3. Confirm the rule exists in the live Prometheus or OpenObserve; the 2026-12-24 discovery found no Speedtest rule.

### Edge, probe and metrics

- HAProxy health check: backend `speedtest-web` is checked on `/readyz`.
- Uptime probe: `speedtest-probe` checks the public `/readyz` and ships the result to OpenObserve.
- Metrics: the center serves `/metrics` on port `18090` inside the network; the edge answers 404 for `/metrics`.

### Deploy and roll back

Run `deploy/prod/prod.sh deploy|rollback|recover|status|logs` from the repository root.

A deploy builds a release and transfers the image and the verified download generation together. The command center applies pending migrations when it starts. Both come from one private build directory, and the helper refuses them unless the center and migrate binaries in the image match the generation's `SHA256SUMS`. The activation helper checks readiness and the served downloads before recording the new image ID and generation. The first activation can import the legacy download directory at `/opt/speedtest/release` as the previous generation, under the same binary check. If the helper refuses or fails, it restores the previous pair or leaves a transaction pending.

The helper starts an older image only when its `speedtest.schema` label lists every migration of the newer one. This applies to automatic restore, `rollback`, finishing an interrupted rollback, and `deploy` of a build that lacks, or changes the content of, a migration of a labelled current image. An image built without the label proves nothing. `rollback` then changes nothing and `deploy` is refused. A failed or interrupted switch keeps its transaction, and new activations are refused. The attempted container keeps running only if its image, mounted generation and served downloads are proven; after an interrupted rollback the same holds for the newer current one. Otherwise the container is stopped. One case needs no schema proof: the transaction records the running container ID before any removal, and if `recover` finds that same container still running its recorded image and serving its verified downloads, the attempted image never ran, so the container is left as it is and the transaction is cleared. Without that proof, including for a transaction that records no container ID, the older image is stopped even when it serves its own matching bytes, because that proves nothing about the database. Nothing runs these checks until an operator issues `recover` or another command after an interrupted attempt. A restore that fails that proof is stopped too.

To go on, stop the center writers (`docker stop speedtest-center`), bring the schema to a state the older image supports by the [migration-specific order](../migrations/README.md), then run `deploy/prod/prod.sh rollback --schema-verified`, or `recover --schema-verified` when a transaction is pending. The option is your attestation; the helper measures nothing about the database, and a backup alone is not proof of compatibility.

A legacy installation is adopted only if its running image matches its download directory. To check without changing anything, compare the output of `docker exec speedtest-center sha256sum /usr/local/bin/speedtest-center /usr/local/bin/speedtest-migrate` with the two matching lines of `/opt/speedtest/release/SHA256SUMS` on the host. If they differ, the deploy is refused and the running center is left as it is.

Rollback restores the recorded previous image and download generation together. If activation was interrupted, check `status` for a pending transaction and use `recover` to settle it. These commands switch the application artifacts only. Follow the database backup and restore procedure for database recovery.

Back up `APP_KEY` separately from the database dumps: without it stored integration secrets cannot be decrypted. Rotate it from the center's authorized runtime environment using [Rotate APP_KEY](operations.md#rotate-app_key).

Before a deploy that migrates PostgreSQL, take and verify a database dump using the approved database connection from the [Backup and restore runbook](operations.md#backup-and-restore).

On a development checkout, run `make test-deploy-prod-fixtures` to exercise the build, activation, recovery and installer cutover with fixture artifacts and mock transport.

### First cutover from a legacy installation

A legacy image carries no `speedtest.schema` label, so the first deploy cannot restore it automatically, even when the new build adds no migration. If that deploy fails after the old container was removed, the helper stops the new container and keeps the transaction. **The center is then down**: the web UI and agent reporting do not work until the operator acts, and new deploys are refused. Plan the first deploy for a window in which the operator can stay until it is resolved.

Before the deploy, take and verify a database dump, and note which source revision the running image was built from and the migration version applied to the database.

When the helper reports `HELD`:

1. Run `deploy/prod/prod.sh status`. It shows the pending transaction and the container state. Run `deploy/prod/prod.sh recover` first if the deploy was interrupted: if the old container was never replaced, `recover` keeps it and nothing else is needed.
2. Leave the new container stopped.
3. Compare the applied migration version with the migrations of the legacy image's source revision. If the new build applied migrations that the legacy image does not support, follow the [migration-specific order](../migrations/README.md) for each of them. A dump alone does not make the old image compatible.
4. Only when you have verified that the legacy image can run on the current schema, run `deploy/prod/prod.sh recover --schema-verified`. It starts the legacy image with the imported copy of its download generation and records that pair as current.
5. Confirm `/readyz` answers 200 and `status` shows no pending transaction.

If you cannot verify compatibility, do not run `recover --schema-verified`. Keep the center stopped and resolve the schema first.

### Operator resolution

| Situation | Check | Action | Owner |
| --- | --- | --- | --- |
| Rollback | `/readyz` failing or server errors after a deploy ([readyz-failing](operations.md#readyz-failing)) | `deploy/prod/prod.sh rollback` restores the recorded previous image and download generation together. It refuses when the previous image lacks a migration of the current one. If a migration requires reverting the schema, stop all center writers, follow the [migration-specific order](../migrations/README.md) and approved [Backup and restore](operations.md#backup-and-restore) procedure, and verify compatibility before starting the image. If `rollback` is refused or a switch reports `HELD`, follow the schema steps in [Deploy and roll back](#deploy-and-roll-back). After rollback, run `status` and confirm `/readyz` returns 200. If `status` shows a pending transaction, run `recover` to settle it. | Release operator |
| Empty result table | `speedtest_last_result_age_seconds` is `-1` and `speedtest_results_total` is 0 | Check retention and ingestion history, then confirm nodes are enabled and scheduled via [no-results](operations.md#no-results). The `-1` sentinel falls below the 7,200-second rule threshold. | Speedtest maintainer |
| Heartbeat fallback | Results are stale and node liveness is unknown | Compare `speedtest_nodes_offline` (5-minute heartbeat) with the built-in status (3 schedule intervals). A fresh heartbeat with stale results is a reason to inspect the schedule and the latest test outcome; a stale heartbeat follows [nodes-offline](operations.md#nodes-offline) | Speedtest maintainer, node owner |
| Failed notification | `speedtest_notification_outbox_pending` rising or deliveries failing ([notifications-stuck](operations.md#notifications-stuck)) | Inspect the recorded delivery state, failure reason and channel settings. Recheck delivery using the runbook and an authorized receiver. | Speedtest maintainer, channel owner |
| Missing release manifest | Missing `release.json` or a manifest entry whose artifact is missing from the served generation under `/opt/speedtest/releases/<id>` | Confirm `release.json` and the referenced agent artifacts through authorized read access. Verify checksums with `sha256sum -c SHA256SUMS` against the complete last-known-good generation, not just the served subset. Do not overwrite or modify an existing generation; it is immutable. Recover using [docs/release.md](release.md) and an approved restore or redeployment, then verify the same mounted artifacts in read-only mode after recovery. | Release operator |
