# Operations

Runbook for the production center. Deployment steps are in
[deployment.md](deployment.md); this page covers what to watch, how to back up
and what happens when parts fail.

## Security posture

- Every response carries a strict `Content-Security-Policy` (no inline script or
  style elements, only style attributes for chart geometry; `connect-src 'self'`, and an `img-src` that always permits
  `https://tile.openstreetmap.org` and `https://*.tile.openstreetmap.org`),
  `X-Content-Type-Options`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`,
  `Permissions-Policy` and `Cross-Origin-Opener-Policy`. The policy does not turn tiles on. Only the application
  performs the opt-in check through `SPEEDTEST_MAP_TILES=osm`, see [Map tiles](#map-tiles). This describes the updated
  disk UI, so when serving the UI from disk (`SPEEDTEST_UI_DIR`) replace the old UI assets on upgrade.
- `Strict-Transport-Security` is sent only when the request is HTTPS (direct TLS
  or `X-Forwarded-Proto: https` from a trusted proxy), so plain-HTTP LAN installs
  are not pinned.
- Terminate TLS in a reverse proxy: see `deploy/speedtest-center.nginx.conf`.
  Outside `APP_ENV=local|test` the center requires HTTPS for sign-in.

## Two-factor sign-in

The owner can turn on an authenticator-app code (TOTP, RFC 6238: SHA-1, 6 digits, 30 seconds, one step of clock skew) in
Settings > Access. It needs `APP_KEY`: the secret is stored AES-GCM encrypted with it and stays hidden after setup.

- **Setup** (`POST /api/auth/2fa/setup`, needs the current password) shows a QR code, the key and an `otpauth://` link once;
  the setting turns on only after a valid code (`POST /api/auth/2fa/enable`), which also returns ten one-time recovery codes
  (shown once, stored as SHA-256 digests).
- **Sign-in**: after the right password the API answers 401 `/problems/two-factor-required`; the UI then asks for the code and
  repeats the request with `code` (an authenticator code or a recovery code). A used code step is never accepted twice and a
  recovery code works once. Wrong codes count against the sign-in rate limit.
- **Turn off** needs the password and a code (`POST /api/auth/2fa/disable`). Turning it on or off is written to the activity log.
- **Lost phone and recovery codes**: on the center host run `[SPEEDTEST_OWNER_EMAIL=you@example.com] speedtest-center disable-2fa`
  (container: `sudo docker exec speedtest-center speedtest-center disable-2fa`). It removes the second factor and signs every
  account session out and revokes its active API access tokens; the password still protects the account. Whoever can run it already controls the host.
- `rotate-app-key` also re-encrypts the stored two-factor secret, so rotating the key does not lock the owner out. A key changed without it makes the secret unreadable: run `disable-2fa`. New-login notifications are part of the notification catalog (JOOST-78).

## Monitoring

`GET /metrics` serves Prometheus text gauges. Access: send
`Authorization: Bearer $SPEEDTEST_METRICS_TOKEN` when that variable is set,
otherwise only a direct loopback peer (not via a proxy) is accepted. The route is
absent if the center has no database.

| Gauge | Alert when |
|---|---|
| `speedtest_nodes_offline` | > 0 for 10 min (no heartbeat for 5 min) |
| `speedtest_last_result_age_seconds` | > 2 × the longest node interval (-1 means no results yet) |
| `speedtest_notification_deliveries_failed` | informational (deleting old rows lowers it; alert on the failure counter) |
| `speedtest_notification_oldest_pending_age_seconds` | informational (includes held messages and scheduled retries) |
| `speedtest_notification_deliveries_overdue` | > 0 (notifier stuck) |
| `speedtest_notification_oldest_submitted_age_seconds` | > 600 (no delivery receipt) |
| `speedtest_notification_delivery_failures_total` | increases in 15 min |
| `speedtest_notification_delivery_uncertain_total` | increases in 15 min |
| `speedtest_notification_outbox_pending` | > 0 for 10 min |
| `speedtest_alerts_open` | informational |
| `speedtest_bandwidth_budget_ratio` | >= 0.8: application emits one budget warning per scope/month; at 1.0 it applies the configured schedule policy |

`/healthz` is process liveness; `/readyz` also pings PostgreSQL.

## Backup and restore

```bash
# nightly: the script needs SPEEDTEST_DB_* in its environment. From a systemd timer use the center's env file:
#   [Service]
#   Type=oneshot
#   EnvironmentFile=%h/.local/opt/speedtest-center/.env
#   ExecStart=%h/.local/opt/speedtest-center/backup.sh %h/backups/speedtest
# From cron or a shell: set -a; . ./.env; set +a  (trusted file only), then:
deploy/backup.sh /var/backups/speedtest        # keeps the newest 14 dumps (KEEP=n)
# restore: stop the center first
deploy/restore.sh /var/backups/speedtest/speedtest-<stamp>.dump speedtest
```

`backup.sh` writes a custom-format dump atomically and verifies it can be listed;
the password goes through `PGPASSWORD`, never argv. `restore.sh` is destructive
and refuses to run unless the database name is repeated as the second argument.
Use PostgreSQL client tools `psql`, `pg_dump`, and `pg_restore` compatible with the
target server and the archive. Restore lists the archive and identifies extensions
owned by an administrator before applying objects in a single transaction. A
preinstalled extension such as `vector` retains its owner and version. A missing
extension required by archived objects can still stop the restore and roll it back.

On PostgreSQL 16.16 and 18.7, the ordinary database owner recovered both fixture
results with the original UUIDs and preserved an unrelated target table. The
admin-owned extension retained its owner and version (`citext` on PostgreSQL
16 and `vector` on PostgreSQL 18). An invalid archive failed validation. A
dependency failure rolled back with both application rows intact.
Rehearsed on 2026-11-03 with 150,000 results and 10 nodes: backup 1 s (4.1 MB),
restore 3 s, row counts equal before and after. Run a restore into a scratch
database after any schema migration. Secrets are stored encrypted with `APP_KEY`:
back up `APP_KEY` separately (never in the same place as the dumps), or restored
integration secrets cannot be decrypted.

## Statistics analytics

Statistics use the existing results, cached geolocation and alert
tables; this feature adds no schema objects. The events endpoint returns at most
500 newest matching marks and sets `truncated` when more exist. ISP attribution
uses the current cached IP organisation when the test engine did not report an
ISP, so refreshing cached geolocation can change historical attribution. The UI
labels this source and explains that unknown ISP rows are excluded by a filter.

The guarded `TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset` integration
test measures all five analytics queries and event marks against 87,600 synthetic
results, two engines, two ISPs and 600 linked alerts, for both the default
primary-engine/all-ISP query and a selective Ookla/Carrier A query. Five samples
are logged per operation. The gate is the MEDIAN of those five, which must stay
below 300 ms: that is the documented budget and what the owner experiences. The
slowest of the five samples is held to its own, looser budget of 600 ms. It is a
maximum and not a percentile: the product's own percentiles are interpolated,
so p95 of five samples is not their maximum. Holding that maximum to the
median's budget, which is what the gate used to do under the name p95, failed
the whole stage whenever one run met a scheduling hiccup on a shared machine. A failure names which of the two missed and by how much. The test logs
`EXPLAIN (ANALYZE, BUFFERS)` plans for summary and events in both filter cases.
The timing test skips when Go coverage instrumentation is enabled because that
changes query latency; run it without coverage on the disposable worktree/test
database. A rollback is a code rollback; no database migration is involved.

## Capacity

`tests/perf/dashboard.mjs` runs a real center with 50 nodes and about
70,000 results and drives 10 concurrent users through the dashboard's API calls
for 30 s. Measurement on staging, 2026-11-03: 1,470 requests, p50 16 ms, p95 262 ms, center CPU
18% of one core, no errors. That is a measurement of that machine on that date. The dashboard
snapshot is shared for 5 s between requests (`dashboard.Cached`), so extra tabs do
not multiply the fleet aggregation. Agent ingestion at 1,000 results/min is
covered by the Go load test; the 5% CPU gate measures the center process during
the paced 60-second workload, excluding startup/shutdown, the generator and PostgreSQL. Linux
`/proc/<pid>/stat` user + system ticks (all process threads) are sampled after
readiness and before shutdown using `getconf CLK_TCK`; the test logs measured
CPU seconds and percentage. This avoids charging startup to ingestion when
other suites compete for CPU, without changing 1,000 committed results/minute
or the 5% threshold. Two full-suite runs on dev-workspaces on 2026-11-03
committed 1,000 results in 60.001/60.002 s with 2.69/2.50 CPU seconds
(4.483%/4.167% of one core). These are development VM measurements, separate
from the staging dashboard benchmark above.

## Failure behaviour

| Failure | Behaviour |
|---|---|
| Center down | Agents keep testing, spool results on disk and upload them when it returns; results are idempotent by id. Rehearsed with a closed/rebound HTTP listener and fresh production handlers: three queued results delivered once in FIFO order, spool empty and PostgreSQL count 3; a second flush delivered nothing. |
| PostgreSQL down | `/readyz` fails, API calls return problem+json 5xx, the pool reconnects on its own when the database is back. Rehearsed on 2026-11-03 through a local TCP fault proxy: existing connections cut and new connections refused; readiness 200 → 503 → 200, authenticated config/commands returned problem+json 5xx, then the same pool reconnected and accepted a result. The shared PostgreSQL service was never restarted; this tests transport loss, not PostgreSQL crash recovery. |
| Agent offline for hours | The node shows offline (`speedtest_nodes_offline`), the offline alert fires, backlog uploads on return. |
| Clock skew on an agent | Measured with −10 and +10 minute timestamps: ingestion accepted both (item status 201), PostgreSQL preserved the exact agent timestamp, and last-result-age was respectively 600 and −600 seconds. Heartbeat last_seen_at used center time in both cases. There is no skew rejection or correction; future results can mask ingestion staleness until center time catches up. Keep NTP running on nodes. |
| Notification target down | Deliveries retry with backoff and end `failed` (see gauge); the alert itself is still recorded. |

### Reproduce the failure rehearsals

Use only a configured disposable database from `.env`, never the live database.
Do not run database suites concurrently. These tests call `db.CheckDestructiveAllowed`
(`APP_ENV` must be `local` or `test`) before reset.

```bash
python3 scripts/geo-test-fixtures.py
go test -race -p 1 -tags integration ./internal/center/server -run 'Test(DatabaseDisconnectRecovery|CenterRestartSpool|AgentClockSkew|MetricsGaugeTransitions)Integration' -count=1 -v
go test -race -p 1 -tags integration ./... -count=1 -v
```

`TestMetricsGaugeTransitionsIntegration` scrapes the production `/metrics`
handler over seeded PostgreSQL rows: offline nodes 0 → 1 → 0, last result age
−1 → 90 → 150 → 0 seconds, failed deliveries 0 → 1 → 0. The collector uses a
controlled clock so exact age assertions do not depend on machine load.
The restart rehearsal composes the real SQLite reporter, HTTP client, center
handlers and PostgreSQL; it complements the JOOST-45 agent harness and the
JOOST-48 browser suite without changing browser flows or the UI.

## Map tiles

The IP & location page uses Leaflet (vendored in `ui/assets/vendor/leaflet`, BSD-2-Clause, no CDN). This applies
to both the embedded UI and a UI served from disk (`SPEEDTEST_UI_DIR`). The Center setting `SPEEDTEST_MAP_TILES`
decides whether a basemap is drawn:

| Value | Result |
|---|---|
| unset or empty (default) | Markers only, on a plain background. No external basemap and no outside request. This is the default after a fresh install or an upgrade. |
| `osm` (exact value) | Standard HTTPS OpenStreetMap tiles for every viewer of the dashboard. |
| anything else (including `off`) | Invalid: the Center refuses to start. Leave the variable unset or empty to stay on markers only. |

The browser learns the choice from `GET /map-tiles.json`, which returns `tiles` empty or the standard tile template
and is sent `no-store`. The setting is not tied to geolocation settings: enabling or disabling geolocation does not
change it.

**Approve before enabling `osm`.** Enabling it discloses viewer activity to a third party, the OpenStreetMap tile
service. Get the operator's approval of that disclosure first. The provider can see the viewer's browser IP address,
the Center's origin (the tile requests use `strict-origin`) and the tile coordinates being viewed. It does not see
the private path or query string of the dashboard. The global `Referrer-Policy: no-referrer` stays in place. Tile
images are requested with anonymous CORS, and the map shows the required OpenStreetMap attribution.

Follow the [OSMF tile usage policy](https://operations.osmfoundation.org/policies/tiles/). Do not bulk download or
prefetch tiles.

To change the setting:

1. Edit `SPEEDTEST_MAP_TILES` where the Center actually reads it (see `.env.example`):
   - Native service: the private `.env` the service loads. Restart the service.
   - Docker (as `deploy/prod/prod.sh` runs it, `docker run --env-file` on the host): edit the host env file, then
     recreate the container with the same image, mounts and options. `docker restart` is not enough: the container
     keeps the environment it was created with.
   - Check which one you have: a value injected into the container environment is not read from a `.env` file.
2. Reload (or close) the dashboard in every open browser tab. A tab that was already open keeps the answer it
   fetched earlier.

Verify: open the IP & location page and check that the basemap appears (`osm`) or that only markers show (unset).
`GET /map-tiles.json` should return an empty `tiles` or the standard template, with `Cache-Control: no-store`. The
browser's network panel should show tile requests only to the OpenStreetMap tile host, and none when unset.

If tiles are blocked (for example a firewall, proxy or content blocker stops the OpenStreetMap host), the markers
still draw on the plain background and the rest of the page works. Allow the host for those viewers or roll back.

Rollback: unset `SPEEDTEST_MAP_TILES` (or set it empty), apply it as in the steps above (restart the native service, or
recreate the Docker container), then reload or close every open tab. Already-open tabs keep drawing tiles until then.
Do not call it rolled back until `GET /map-tiles.json` returns an empty `tiles` and the network panel shows no new
tile requests after a reload. The demo preview keeps the illustrative drawn map.

## Rotate APP_KEY

Run `center rotate-app-key` offline from the release directory, using its `.env`
for database configuration. **Back up the database first**, verify the dump, and
keep the current APP_KEY separately in protected storage. Stop every center
instance and background writer before rotation, and leave them stopped until
APP_KEY is updated. Agents can keep spooling while the center is unavailable.
Never run a center with the old key after a successful rotation. Finish all queued
or running SSH installation jobs before stopping writers; rotation refuses while
`installer_jobs.status` is `pending` (queued) or `running`.

The command accepts two base64-encoded 32-byte keys (optional `base64:` prefix),
OLD then NEW on separate stdin lines. Prepare the input in a private 0600 file
using a secret manager or protected editor; do not type keys in shell commands,
arguments, history, logs or terminal recordings. Disable shell tracing.

```bash
systemctl --user stop speedtest-center
# Take and verify the database backup as described above before proceeding.
./speedtest-center rotate-app-key < /secure/path/rotation-keys
# On success: update APP_KEY in the private .env to NEW, then remove the input file.
systemctl --user start speedtest-center
systemctl --user status speedtest-center
```

Alternatively inject **both** `OLD_APP_KEY` and `NEW_APP_KEY` through a protected
process environment; both default to empty and stdin is used when both are empty.
A partial environment pair, invalid encoding/length, identical keys, or any argv
is refused. The command never prints keys, plaintext, row identifiers or database
diagnostics. Environment values override `.env`; clear obsolete inherited APP_KEY
before restarting. Do not store rotation variables in the long-running service.

One transaction locks `installer_jobs`, `installer_idempotency`, `settings` and
`api_idempotency`, checks that no installation is active, clears installer HMAC
idempotency records, reseals every encrypted value with a fresh AES-GCM nonce, and decrypts the **stored** replacement using
NEW before commit. Settings use no associated data; idempotency responses retain
their principal/operation/key-hash associated data, including expired records and
alert-rule responses. The `enrollment_key` setting is a SHA-256 hash, so it stays
unchanged, as do plaintext settings, revision/timestamps and other metadata.
Working memory is bounded to 100 records; locks last until commit, so schedule a
maintenance window proportional to stored secret/replay volume.

Installer request hashes use HMAC-SHA256 keyed by APP_KEY and cannot be rekeyed
because SSH credentials are never persisted. Rotation deletes **all**
`installer_idempotency` records, including expired rows, in the same transaction.
These records normally protect retries for 24 hours. A client retry of an
installation request made before rotation is treated as a **new request**, without
replay; it must satisfy normal probe validation. Installation history is retained.
`installer_probe_idempotency` uses unkeyed SHA-256 and stays unchanged. Node and
alert ciphertext replay records are re-encrypted and retain replay behavior.
Reversing rotation cannot restore deleted installer retry records.

Success prints `APP_KEY rotation committed: N values verified; M APP_KEY-HMAC
idempotency records cleared (pre-rotation retries are new requests); update APP_KEY
before restarting the center`. Exit 1 means failure; an error before commit rolls
back every change. If the connection fails during commit, the outcome can be
uncertain: keep writers stopped and verify which key decrypts stored data before
retrying or restoring. Never blindly retry or switch APP_KEY in that situation.
After a confirmed rollback keep OLD. After confirmed success use NEW and verify
readiness, notification delivery and an idempotent node operation. To reverse a
confirmed rotation while writers remain stopped, run the same command with NEW
then OLD and restore APP_KEY to OLD only after it commits. For disaster recovery,
restore the pre-rotation dump **together with OLD**; retain the corresponding key
for older backups even after successful rotation. Never restore a dump with a
mismatched key.

Reproduce automated coverage on a disposable worktree DB:

```bash
go test -race -p 1 -tags integration ./cmd/center -run 'TestRotateAppKey' -count=1 -v
# Three consecutive operator-process and consumer E2E runs:
go test -race -p 1 -tags integration ./cmd/center -run 'TestRotateAppKey(Command|Consumers)EndToEndIntegration$' -count=3 -v
```

`TestRotateAppKeyCommandEndToEndIntegration` builds and runs the real command with
stdin and environment keys, verifies decryption through a fresh process boundary,
reverses rotation and checks wrong-key refusal. `TestRotateAppKeyIntegration`
checks all ciphertext formats, expired records, multi-batch processing and hash
preservation. `TestRotateAppKeyConsumersEndToEndIntegration` checks the real node
idempotency service, notification settings consumer and installer retry semantics
after changing keys. Its installer consumer uses a stopped worker pool to test
persistence/retries without performing an unrelated remote SSH installation.
`TestRotateAppKeyRollbackIntegration` injects corrupted data, write
failure and stored-byte verification failure and asserts the entire snapshot is
unchanged. This operator CLI flow has its own process E2E; it changes no browser
flow in JOOST-45/JOOST-48.

`TestRotateAppKeyInstallerPolicyIntegration` verifies active-job refusal, atomic
HMAC invalidation (including failure rollback), cleared counts and retained history.

## Activity log

Every successful owner change (adding, editing or removing a node, schedules, alert rules and acknowledgements, settings, enrolment key,
test notifications, password change) is recorded in `audit_log` with who (the signed-in e-mail), what (a plain sentence plus an action
code such as `node.update`), the item id and the address it came from. Credential-reset entries also name how many sessions ended and
API access tokens were revoked. Request bodies, passwords, keys, token values and token hashes are never stored. Read it in Settings >
Activity log or with `GET /api/audit?action=node.`. Entries follow the results retention period and are removed by the same nightly job;
with retention set to "keep everything" they are kept. Password changes and operator recovery commands write their credential-reset
entry in the same transaction, so an audit failure rolls the reset back. Other route audit failures are logged and never block their
change. Sign-ins and sign-outs are not recorded (they carry no change).

## Runbook

Each alert in [observability.md](observability.md#alerts) links here. Commands assume the systemd install; for the Docker staging stack
use `sg docker -c "docker logs speedtest-staging"` and `deploy/docker/stg.sh status`.

<a id="center-down"></a>

### probe-unreachable
A probe received no HTTP reply from the same target twice in three minutes, since its last reply. In the readiness logs,
check the target, outcome and stage of each probe. Verify internal readiness at `http://127.0.0.1:8080/readyz`. If it answers
200, check the public path through DNS, TCP and TLS. If internal readiness also fails, inspect
`systemctl --user status speedtest-center` and `journalctl --user -u speedtest-center -n 100` before restarting.
A `connect_failed` outcome (stage `connect`) covers every refused or otherwise failed connection; it cannot tell a refusal from an unreachable network. Any new HTTP reply ends the reachability condition. A non-200 reply is evaluated separately.

### probe-target-invalid
The uptime probe logged `outcome=invalid_target`: it could not build its request, so **it is checking nothing** (this is a
configuration fault, not evidence that the center is down, and no outage alert fires for it). Look at the `PROBE_URL` of the probe
container or unit: it must be `http://` or `https://` in lower case, an ASCII host or a bracketed IPv6 literal, an optional port from 1 to
65535, and a base path of letters, digits and `._~%/+=,:-` only (no space, `;` or `@`). An `@` anywhere after the
authority split, including a query or fragment, is rejected to avoid ambiguous userinfo. Fix it and restart the probe; the alert
clears five minutes after the last `invalid_target` line. The alert row carries only `outcome`, `stage` and `curl_family`; `target=invalid` in
the log line is deliberate, the raw value is never logged. `curl_family=url` on a normal-looking target means curl itself rejected the URL
(exit 3).

When upgrading the probe, deploy the updated probe before reconciling its alerts in OpenObserve. Confirm a fresh `component=probe` record in `speedtest_logs` and check that `outcome`, `stage` and `curl_family` exist in the stream schema. The OpenObserve stream schema API is `GET /api/{org}/streams/speedtest_logs/schema?type=logs`. Keep the current alert definitions until those fields exist. The outage queries can then also evaluate older records that have a null outcome.

### readyz-failing
A target returned two non-200 readiness responses within five minutes since its last HTTP 200. Compare the public and internal
responses before attributing the failure to the Center. An internal 503 can indicate database connectivity. Inspect the response
body, PostgreSQL availability and the `speedtest_db_pool_*` metrics.

### server-errors
5xx answers or ERROR lines. 1) Sentry shows the grouped issue with its release; open it first. 2) In OpenObserve logs:
`SELECT * FROM "speedtest_logs" WHERE level='ERROR' ORDER BY _timestamp DESC LIMIT 50`; use `request_id` to follow one request.
3) After a deployment, roll back to the previous binary (docs/deployment.md) if the errors started with it.

### slow-requests
p95 above 1 s. 1) Dashboard: is the database pool saturated, is CPU high? 2) The statistics and dashboard queries are the heaviest;
check the data volume (`SELECT count(*) FROM results`) and the retention period (Settings > Data). 3) `EXPLAIN ANALYZE` the query named
in the slow log line. The staging measurement in the capacity section used this load (`tests/perf/dashboard.mjs`).

### no-results
No node reported for two hours. 1) Nodes page: are all nodes offline (center or network problem) or one (see nodes-offline)? 2) Is the
schedule paused by quiet hours or by every node being paused (Schedules page)? 3) `speedtest_results_ingested_total{status="rejected"}`
rising means agents are sending results the center refuses: read the center's WARN lines.

### nodes-offline
A node stopped sending heartbeats. 1) On the node: `systemctl status speedtest-agent`, `journalctl -u speedtest-agent -n 100`. 2) Can it reach
the center URL (`curl -sS <center>/healthz`)? A changed IP, a firewall or an expired certificate are the usual causes. 3) A rejected
credential shows as `401` in the agent log: re-enrol it from the node's page or run `speedtest-agent enroll --repair`.

### notifications-stuck
Messages are failing or waiting. 1) Settings > Notifications > Send a test for the channel: the answer names the failure class.
2) `curl -sS .../metrics | grep notification` for backlog, failures and the age of the oldest message. 3) Wrong chat id, revoked token
or an unreachable SMTP/webhook host are the usual causes; fix the setting and the held messages are retried by themselves
(they expire after 24 h). Notification quiet hours also hold alert messages on purpose.
Use the installed `speedtest-center mail-preflight` executable with the service environment and an explicit recipient on stdin.
[Mail-preflight commands for systemd and Docker](mail-preflight.md#usage). The probe confirms envelope acceptance. Verify delivery with an authorized mailbox receipt.

The stuck alert counts only overdue messages: pending more than 10 minutes past their next attempt. Held messages and
scheduled retries are pending but not overdue. The failing alert follows the failure counter, so deleting old failed rows
neither raises nor hides it.

### notifications-receipt-delayed
A message was submitted to the provider more than 10 minutes ago and no delivery receipt has arrived.
This alert concerns channels in submitted mode, where the provider accepts a message first and reports delivery later.
Channels in direct mode get their outcome when the send call returns and never enter the submitted state.

1. Check the provider's status and the channel's delivery log.
2. Treat the delivery as unknown until a receipt arrives.
3. Remember that a provider receipt only shows that the provider reports the message as delivered. Only the recipient can confirm that the message arrived.
4. Do not resend the message. The worker does not resend it either.
5. Wait for the receipt, or ask the provider or the recipient to confirm the outcome.
6. Right after an upgrade the age of older submitted messages is a lower bound. See notification-metrics-upgrade for details.

### notifications-uncertain
The center could not tell whether the shared Telegram service accepted a message, so the delivery is unknown.
In this revision only deliveries sent through the shared Telegram service can become uncertain.
Direct routes never enter this state and do not get shared receipts.

1. Check the Telegram chat history to see whether the message was posted.
2. Ask the recipient to confirm arrival when the provider record is not conclusive.
3. Do not resubmit blindly because a resend can duplicate the message.
4. Rely on the worker to leave the delivery alone. It never resends a delivery in a terminal state, even after a duplicate or out-of-order status.
5. Do not send a new test message until the channel owner authorizes it.

### notification-metrics-upgrade
1) Apply migration 00047 before starting the new center. It adds `notification_deliveries.submitted_at` and the table
`notification_delivery_transitions`, with `failed` and `uncertain` seeded at 0. 2) While an older worker still runs after the
migration, it does not update the counters or `submitted_at`: transitions in that interval are not counted and new submissions
are missing from the receipt age. Keep that interval short and check `speedtest_notification_deliveries_failed` for it.
3) The counters start at 0 on upgrade and restart from 0 after a downgrade that removes the migration; `increase()` treats
this as a reset. 4) Rows already submitted at migration time get the migration time as `submitted_at`, so their age is a
lower bound and receipt-delayed can fire 10 minutes after the upgrade. 5) Recovery: fix the channel, then confirm each failed
or uncertain message at the provider before any manual resend; never resubmit in bulk.

### database-pool
The pool is almost fully used. 1) `SPEEDTEST_DB_MAX_CONNS` (default 10): raise it if PostgreSQL has room (`SHOW max_connections`).
2) A slow query holding connections shows in `pg_stat_activity`. 3) Restart is a last resort and only hides the cause.

### background-jobs
Two alerts watch these loops, because they do not run at the same rate and one threshold cannot judge both.
`job-stale` covers the loops that run continuously (alerts, notifications) and fires after 15 minutes.
`daily-job-stale` covers the loops that run once a day (retention, the geolocation backfill) and fires after
26 hours, which is a day plus the margin a late start needs. Measured on 2026-12-16: a single 15-minute
threshold over every loop reported the geolocation backfill as stale for about 23 hours of every day, and the
retention loop was quiet only because the rule excluded it by name.
1) Sentry has the failure with `loop=` tag; the log line names the step. 2) Most causes are the database (see
readyz-failing). 3) Settings > Data shows the last run of the nightly retention job.

### disk-space
Less than 15% free. 1) `df -h` and `du -sh` of the PostgreSQL data directory, the backups directory and the journal. 2) Lower the
retention period (Settings > Data) and run `VACUUM`; prune old dumps (`KEEP=` in `deploy/backup.sh`); `journalctl --vacuum-size=500M`.

### certificate-expiry
The TLS certificate expires in under 14 days. Renew it (certbot/ACME or your CA), reload nginx (`nginx -t && systemctl reload nginx`),
and check `curl -vI https://<host>/readyz`. The probe's `cert_days` confirms the new date within a minute.

## Per-engine measurement operations

In Node → Settings → Test engines, set each installed engine's interval and enabled
switch, then save. An uninstalled engine explains how to repair installation.
Ookla remains the new-node default at 60 minutes. LibreSpeed starts disabled until
selected, with a 60 minute default. When several nodes share a public IP, increase
their Ookla intervals: the Ookla CLI can rate limit by public IP. Choose one engine
in dashboard, results or statistics before interpreting trends; different engines
are never averaged together. Alert rules without an engine evaluate the primary
engine only.

A change to how often an engine runs opens a review before anything is written.
This covers the interval or enabled switch in Test engines and the How often
selector on the Schedules page, which sets the primary engine's interval only. The review shows
tests per continuous day (48 at 30 minutes, 288 at 5 minutes) and the estimated
test data per month now and after the change. It also shows the difference and
the shared budget check. Cancel, Close, Escape or the backdrop write nothing. One
confirmation performs one write. If the draft is edited, a newer choice is staged,
or schedules change elsewhere during the review, the write is refused. Reload and
review again. Offset and server changes save without a review.

Estimates are based on complete tests for that node and engine in the last 30
days. A complete test has status ok or degraded and has both byte counts. The
daily estimate is the average bytes down plus up multiplied by tests per day
(1440 divided by the interval in minutes); the monthly estimate is the daily
estimate multiplied by a fixed 30 days. Failed or incomplete tests are counted
and shown but excluded from the average. With no complete tests the estimates are
Unknown, not zero, no interval is recommended, and the budget check reports
missing measurements when a budget is configured. The current estimate uses the
saved interval only while both the engine schedule and its node are enabled;
otherwise the current schedule is reported as not scheduled, with no current
estimate or difference. Pause hours are not subtracted, so fewer tests may run
than shown.

The budget check compares each 30-day estimate with the remaining allowance of
the tightest shared budget. The node budget and the global budget each reserve
the estimated traffic of every other enabled engine schedule in their scope at
its saved interval, including enabled schedules on a disabled node; the budget
with the smallest remainder applies. It reports within, crosses, already used up,
or no shared budget configured. Missing measurements for the reviewed engine are
reported first. Otherwise, if any other enabled schedule in a configured budget's
scope has no complete tests in the last 30 days, the check is Unknown. Each check
assumes the other engines keep
their saved schedules. Several changes at once show a combined difference but no
combined verdict, and together they can use more of the budget than any single
check shows. Figures are test traffic measured by the dashboard, not provider
charges.

For a center binary rollback, stop all center writers before rolling back
migration 00015 and restoring the previous binary. Start the previous binary
only after the database default is back to 30 minutes; its node-create response
assumes that former default. The current binary reports the value actually
inserted, so node creation remains consistent if 00015 is rolled back while the
current binary is running.

Migration 00010 keeps the single-row legacy `schedules` table, backfills
`engine_schedules`, and adds `results.engine NOT NULL DEFAULT 'ookla'`. New code
mirrors the primary schedule transactionally. Legacy result inserts still
default to Ookla. Upgrade the center and agent before enabling LibreSpeed.
See [engine compatibility](engine.md#fleet-compatibility) for the switch procedure.
On a verified disposable worktree database, `make migrate-down` rolls back 00010;
legacy schedules and result rows survive, while per-engine schedules, capabilities
and result engine labels are removed. Stop new agents before rollback, and use the
old binary afterwards. `make migrate` reapplies and backfills the legacy state.
Rollback deliberately cannot reconstruct removed LibreSpeed schedule/identity
metadata. Production rollback/deployment remains an owner-controlled operation.
