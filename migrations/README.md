# PostgreSQL migrations

`00001_initial.sql` creates the initial schema. `00002_node_enrollment_idempotency.sql`
adds encrypted response replay records used by retryable credential issuance.
`00003_nullable_ip_and_server_identity.sql` allows unknown IPs only for failed
results and requires a typed server identity (name or host) for successful ones.
Numeric server IDs remain positive when present but may be unavailable.
`00004_ip_history.sql` adds per-node/address counters, the ordered timeline index
and durable change signals; it backfills history/counters without replaying alerts.
`00005_alert_engine.sql` adds rule revisions, active-event references, result-
keyed event deduplication and the event-keyed notification handoff to JOOST-30.
Its down migration preserves results, cached locations and derived history; see
[IP history rollback and consumer rules](../docs/ip-history.md).
`00007_ssh_installations.sql` adds short-lived host-key probes, installation job
state and replayable progress events, with hashed idempotency keys and an active
installation limit per node. It stores no SSH credentials or enrollment tokens.
`00010_engine_schedules.sql` adds per-engine schedules and result identity;
existing nodes and results backfill to Ookla. Develop migrations 19–22 add API
tokens, audit authentication metadata and ISP management. JOOST-78 migrations
start after that baseline: `00026_alert_event_payload.sql` adds event keys and
placeholder payloads to alert history; `00027_notification_events.sql` adds
event overrides, per-node switches and templates; `00028_alert_streak_timestamps.sql`
adds event thresholds, cooldowns, repeat intervals and maintenance windows;
`00029_notification_defaults.sql` seeds missing default rules and quiet-hour
defaults without replacing owner rules; `00030_system_notification_events.sql`
permits events without a node; `00031_notification_escalation.sql` records
delivery escalation time; and `00032_notification_auth_activity.sql` stores
bounded login-failure counts and new sign-in IPs without retaining credentials.
Upgrading from develop migration 22 applies versions 23–36 in order. These
changes are additive; the 1.0.0 binary continues to use its existing tables and
columns.

`00006_notification_deliveries.sql` adds durable per-event/channel attempts and retry scheduling.
`00019_api_access_tokens.sql` adds owner-scoped API tokens with named permissions,
optional expiry, last-use and revocation timestamps, and only a 32-byte token
digest. Its down migration removes that table and its index.
`00010_engine_schedules.sql` adds per-engine schedules with a 60-minute default;
Ookla writes remain mirrored to the legacy `schedules` table.
`00015_default_schedule_60.sql` changes only the `schedules.interval_minutes`
column default from 30 to 60. It does not update existing schedule rows or
30-minute result/history fixtures. Rolling back 00015 restores the former 30-
minute default without changing rows; `engine_schedules` keeps its 60-minute
default. New node creation copies the resulting schedule into its Ookla row.
The create-node response reports the inserted schedule values, including when
00015 has been rolled back. During a binary rollout, stop all center writers,
apply the migration, deploy the matching center binary, then start the center.
For rollback, stop all center writers, roll back 00015, restore the previous
center binary, then start it. Do not run an older center binary against the
new default: that version reports a hard-coded 30-minute response after 00015
has changed the database default to 60.
`00020_audit_authentication_source.sql` records whether each audited change used
a session or bearer credential and stores only the non-secret bearer token ID.
Token creation audit targets also retain the newly created token ID.
`00021_isp_entities.sql` adds ASN-derived ISP entities, plans and links from
results, addresses, IP history and alert events. `00022_isp_plan_default_provenance.sql`
tracks download and upload defaults independently so plan changes update only
speeds that still follow the advertised values. Existing rows start with both
flags false; the migration does not infer provenance from numeric equality.
`00025_node_engine_servers.sql` adds per-node/per-engine server catalogs,
engine-scoped discovery commands and pins. Existing engine pins are backfilled
from `nodes.server_id`; the legacy column remains synchronized for older agents.
Results store whether the measurement-time selection and pin are known; old rows
remain unknown. Terminal catalog acknowledgements store a payload digest to reject
conflicting retries without replacing a newer catalog refresh.
`00033_bandwidth_usage_budgets.sql` adds a monthly per-node/engine byte rollup
refreshed when a budget is configured and maintained by an insert trigger while
budgets exist (so older center writers remain compatible),
optional global/node budget state, a durable budget-event extension queue and
`00021_isp_entities.sql` adds ASN-derived ISP entities, plan records and links
from results, addresses, IP history and alert events. `00022_isp_plan_default_provenance.sql`
adds separate per-speed flags so plan updates change only expected speeds that
still follow the advertised defaults. Existing rows start with both flags false;
the migration does not infer default provenance from numeric equality. Owners can
clear and reassign a plan to opt an existing node into advertised defaults. Its
down migration removes those flags and leaves node speeds and plan assignments
otherwise intact.
`00034_geo_provider_usage.sql` adds durable online-provider usage, cooldowns
and a resumable node-first geolocation refresh cursor. Its down migration
preserves cached locations and address history. `00035_geo_provider_rolling_window.sql`
adds the persisted next-request time used to enforce ip-api's 15-per-minute batch
limit across minute boundaries; its down migration drops only that column.
`00036_notification_delivery_filter_indexes.sql` adds ordered status, channel and
status/channel indexes for the owner delivery-history filters, so each filtered
count and newest-first page uses an index instead of scanning the table; its down
migration drops only those indexes.
`00037_digest_periods.sql` adds durable daily and weekly digest period claims,
their time-zone snapshot, expiring lease, retry time and completion marker. Its
`digest_schedule_state` table stores the per-kind initialization boundary and
schedule watermark used to recover missed periods in bounded batches. The
primary key on kind and local date keeps one completion when the owner time zone
changes; its down migration drops both digest tables and the pending index.
`00041_engine_schedule_evidence.sql` adds nullable `engine_schedules.valid_since`.
Existing rows keep NULL; no history is backfilled. New rows default to `now()`. A
row trigger resets the value to `now()` when revision, interval, offset or enabled
changes, so every writer is covered, including stagger. Timestamp-only and no-op
updates leave it unchanged. A guard trigger runs on
`UPDATE OF interval_minutes, offset_minutes, enabled` on `schedules`. For nodes
whose primary engine is not Ookla, it rejects (SQLSTATE 23514) any mirror tuple
that differs from the primary engine row or has no primary engine row. Revision-only
updates and Ookla-primary nodes are not affected. Current writers update engine
rows first and then mirror them. See Version 41 rollback.
Migration 00047 adds the nullable `notification_deliveries.submitted_at` column
and the `notification_delivery_transitions` table keyed by outcome, with
`failed` and `uncertain` seeded at 0. Rows already submitted get the migration
time as `submitted_at`, which is a lower bound. Its down migration drops the
column and the table, so the counters restart from 0 after a rollback.
`00050_geo_provider_lease.sql` adds the nullable token of the one in-flight request
of a paced geolocation provider and the lowest per-minute allowance used on the
shared ledger. Its down migration drops those two columns; every center that
expects them must be stopped first, because reservations for all providers use
the same statement. `00051_results_history_order.sql` builds the descending
history index concurrently for pagination, then drops it concurrently on rollback.
An upgrade retry rebuilds an invalid index left by an interrupted build and
reuses a valid index left by an interrupted journal write. A conflicting object
under either migration index name stops the upgrade before index changes.
Rollback rejects a conflicting object at the canonical name, and a retry also
succeeds if the index is already gone.
Its upgrade follows the released geolocation lease migration at version 50.
SQL files are embedded by
`migrations.Files`; the migration binary needs no source directory at runtime.
Goose records applied versions in `goose_db_version`. Add a new numbered file
with `-- +goose Up` and `-- +goose Down` sections for each schema change; never
rewrite a version that has been released. Each version runs in a transaction.
A PostgreSQL session advisory lock serializes migration processes.

## Run and roll back

Configure the `SPEEDTEST_DB_*` variables documented in `.env.example` in a
private, ignored `.env` in the current directory. Migration commands require
that file; existing process environment values take precedence. Neither
commands nor errors print connection strings, SQL or credentials.

Before **every** database migration, seed or integration test, run the workspace database guard
(`scripts/dev/guard`) from the worktree and do not proceed if it fails.
The program itself only requires `APP_ENV` to be `local` or `test` for destructive operations.

Never run development migrations against the live `speedtest` database.
Provisioning and deploying live databases belong to the operator/deploy flow.
The migration library itself supports production databases; it does not encode
a development machine's service address or database name.

```bash
make migrate       # apply all pending versions; repeated up is a no-op
# Verify the database again before rolling back.
make migrate-down  # roll back exactly the latest applied version
```

Version 1 rollback **deletes all application tables and their data**. Before an
operator-authorized production rollback, take a backup and rehearse restoring
it on an isolated database. Rollback uses dependency order without `CASCADE`;
an unexpected external dependency fails and rolls back the whole transaction.
A failed migration leaves the schema and version unchanged. Resolve the cause
before retrying; do not edit the version journal to mark a failed migration as
applied. At version zero, down returns a safe error. Goose's journal remains so
that a subsequent up can reapply version 1.

## Storage contract

| Table | Purpose |
| --- | --- |
| `users` | UUID identity, case-insensitive unique email, password hash |
| `sessions` | Hashed opaque token and CSRF token, optional user for anonymous bootstrap, expiry |
| `nodes` | Independent node settings, expected speeds, binding, revision and heartbeat |
| `node_credentials` | Hashed single-use enrollment tokens and bearer credentials, expiration/revocation |
| `results` | Client UUID, normalized nullable measurements, original engine JSON and metadata, failure class, and measurement-time server pin snapshot |
| `ip_addresses` | IPv4/IPv6 host address and cached geolocation JSON |
| `node_ip_history` | Measurement-ordered address boundaries per node (initial row has null from_ip) |
| `node_ip_addresses` | Per-node/address counts, first/last measurement time and speed sums |
| `ip_change_signals` | Durable newest-only IP-change handoff to the alert engine |
| `schedules` | One interval/offset configuration per node; mirrors the primary engine schedule (guarded for non-Ookla primaries) |
| `alert_rules` | Threshold, selected nodes, channels and severity (`info`, `warn`, `crit`) |
| `alert_events` | Alert history, resolution and acknowledgement |
| `alert_state` | Per-rule/per-node evaluation state |
| `alert_notification_outbox` | One event-keyed, channel-snapshotted handoff to JOOST-30 |
| `maintenance_jobs` | Status of owner-started maintenance work (bulk alert acknowledgement, later IP refresh) polled at `/api/jobs/{id}` |
| `settings` | Public JSON or encrypted secret bytes, revision |
| `monthly_report_runs` | Durable scheduled-report delivery attempts, retry time, and expiring claim lease |
| `digest_periods` | Daily/weekly digest period key, time-zone snapshot, attempt/retry state, expiring claim lease and completion marker |
| `digest_schedule_state` | Per-kind initialization boundary, current scheduling time zone and persisted watermark for bounded late-period recovery |
| `api_idempotency` | Hashed request identity and encrypted one-time issuance responses, expiring after 24 hours |
| `agent_commands` | Per-node command lifecycle and progress |
| `node_engine_servers` | Per-node/per-engine discovered server JSON, pin and refresh timestamp |
| `installer_probes` | Expiring unauthenticated SSH host-key observations; one use per install |
| `installer_probe_idempotency` | Probe replay identity and request digest, expiring after 24 hours |
| `installer_jobs` | Owner-scoped installation state; at most one active job per node |
| `installer_events` | Safe, replayable plain-language progress events |
| `installer_idempotency` | HMAC-protected install request digest and job link, expiring after 24 hours |
| `audit_log` | Owner changes, authentication method, optional bearer credential ID, and resolved client address; never bearer values |
| `usage_monthly_totals` | Insert-maintained UTC calendar-month byte totals by node and engine |
| `usage_budgets` | Optional global or per-node monthly byte limits and at-limit action |
| `usage_budget_events` | Deduplicated warning/limit/action events and JOOST-78 extension queue |
| `usage_budget_overrides` | Original schedule state used for next-month restoration |
| `notification_event_settings` | Owner overrides for event enabled state, severity and channels |
| `notification_event_node_settings` | Per-node enable overrides for node-scoped events |
| `notification_templates` | Per-event, per-channel owner template overrides |
| `notification_login_failures` | Source IP and timestamp for failed-login burst thresholds; rows older than one day are pruned on new failures |
| `notification_signin_locations` | Previously seen owner identifier/IP pairs for first-seen sign-in notifications |
| `api_access_tokens` | Owner-scoped bearer token metadata, expiry and last-use timestamps, and unique SHA-256 digest |

All IDs are UUIDs. A result ID has **no server default**, so retries cannot
accidentally obtain another identity. The primary key rejects duplicate UUIDs;
the ingestion API must compare payloads and return duplicate/conflict outcomes.
That query/ingestion behavior is outside this ticket.

Every timestamp, including the goose journal, is `timestamptz`. `db.Open` sets
UTC on every pool connection; PostgreSQL stores instants and accepts explicit
offsets. Mbps fields are `double precision`, latency is milliseconds, loss is
percent, duration is seconds and byte counts are `bigint`. Failed measurements
can remain SQL NULL, preserving the difference from a real zero. `raw` retains
the original JSON. Successful/degraded results require down/up/ping/server ID;
failed results require an error. Nonfinite speeds/latencies are rejected.

`results(node_id, ts)` supports per-node ranges and `results(ts)` supports fleet
ranges/retention. Additional foreign-key/history indexes support cleanup and
bounded queries. Query code and performance endpoints are future tickets.
Nodes own their credentials, results, schedules, history, alerts and commands;
deleting a node cascades its owned rows. IP cache rows remain reusable.
Deleting an alert rule keeps events with a NULL rule ID. Command result links
must belong to the same node and are cleared when that result is deleted.

No plaintext secret column is provided. Authentication code must hash passwords
and token values before insertion; settings code must encrypt recoverable
secrets using the application's key before storing `secret_ciphertext`. SQL
cannot prove that supplied hash/ciphertext bytes were cryptographically derived.
Settings public JSON and secret bytes are mutually exclusive per key. Selected
node UUID arrays in alert rules are deliberately a configuration value; the
future API validates existence/uniqueness, as well as channel uniqueness and
other cross-field rules. No WAN, peer-node or load-balancer relationship exists.

`node_engine_servers.pinned_server_id IS NULL` means automatic server selection for that engine;
the legacy `nodes.server_id` mirrors the primary engine's pin for compatibility;
`interval`/`offset` wire fields map to `schedules.interval_minutes` and
`offset_minutes`. Node APIs join schedules; they must not duplicate schedule
state in nodes. Global settings and quiet hours are keyed JSON values rather
than schema columns; defaults are applied by the settings implementation.

## Verification

No local database server or runtime container is started. After the safety
check, run against the worktree/test database named in `.env`:

```bash
go test -race -p 1 -tags integration ./... -count=1 -coverprofile=.tmp/coverage-db.out
go tool cover -func=.tmp/coverage-db.out
make ci
```

Create `.tmp/` first for the coverage artifact. Integration tests fail closed
without `.env` and without `APP_ENV` set to `local` or `test`.
Each suite resets the project tables and goose journal after checking `APP_ENV`, and leaves the schema empty on cleanup.
The geo suite applies its own schema before testing. These are destructive
fixtures: use only a disposable test/worktree database. Always use `-p 1` and
`-count=1`; never run separate integration commands or parallel tests against
the same database concurrently. Migration suites apply version 1, insert
synthetic fixtures across the application tables, roll back populated data, reapply
concurrently and clean up.
They verify UUID uniqueness, foreign keys, bounds, nulls, IPv6, UTC precision,
indexes, cancellation and transactional failure on an external view dependency.
Never point this destructive rehearsal at data you need to keep.

`pgx/v5` is required by the ticket; goose supplies versioning/locking/atomicity;
`godotenv` parses `.env` without fragile shell interpolation. All are pinned in
`go.mod`/`go.sum`. Their transitive dependencies do not add database servers or
runtime services.

This migration ticket implemented no HTTP endpoint, agent runtime or UI flow.
Owner authentication is implemented separately in `internal/center/auth` and
`internal/center/server`; remaining browser E2E, real-agent staging soak and
screenshots belong to their implementation/QA tickets. No deployment is
performed by database migrations.

## Version 3 rollback

Upgrade the center before starting agents that can send the new nullable fields.
The migration retains existing successful rows: an older row without a named
server receives a display name derived from its existing numeric server ID.
No IP is inferred or fabricated. The IP foreign key still protects known values.

Version 3 down is deliberately lossless: it refuses when rows have null IPs or
successful rows have null numeric server IDs. It never deletes such measurements
or invents replacement values. Before an authorized downgrade, stop agents and
retain/export incompatible rows through the operator's backup process. On the
verified disposable test database, the integration suite removes only its own
fixtures to demonstrate down/up with compatible populated data. The refused down
is transactional: data and the migration version stay unchanged. After resolving
compatibility, run `make migrate-down`; reapply with `make migrate`.

## Version 6 rollback

Stop the center's notification workers before an authorized rollback. Verify the
non-live target as above, then `make migrate-down` rolls back version 6 only.
This deletes delivery history and retry state; alert events, the outbox and
Settings remain. Consumed outbox rows remain consumed, so reapplying version 6
with `make migrate` does not resend previously consumed events. Preserve delivery
history through the operator backup process when needed. On a disposable test
DB, `TestNotificationMigrationRollback` rehearses populated down/up and verifies
that events and consumed markers survive without replaying old deliveries.

## Version 16 rollback

Version 16 adds `results.failure_class` as a non-null fixed-vocabulary column
with default `other` and a partial index for failed results. The previous center
binary remains compatible: existing result inserts use the column default and
older queries ignore the added field. To roll back the application, switch to
the previous center binary before running `make migrate-down`; the JOOST-73
binary requires the column.

Version 16 down removes the index and column but preserves result rows and their
measurements. The failure-class values are discarded; reapplying version 16
assigns `other` to existing rows. On a verified disposable worktree database,
`TestFailureClassMigrationDefaultAndRollback` verifies populated down/up,
existing-row defaults, accepted classes, rejection of unknown values, and result
retention. Rehearse any production rollback on a protected realistic-data copy
under the owner's separate deployment decision.

## Version 21 rollback

Migration 21 is additive. Its down migration removes `list_servers` commands,
the new per-engine catalog table and the command `engine` column; it preserves legacy
node settings and results. Reapplying the migration backfills a primary-engine pin
from `nodes.server_id`. `TestServerCatalogMigrationUpDownIntegration` verifies the
backfill, down schema and preservation of the legacy pin on the disposable worktree DB.

## Version 41 rollback

Version 41 down refuses with SQLSTATE 55000 while any node has a non-Ookla primary
engine. It holds a share lock on `nodes` until the migration transaction commits, so
no node can switch primary after the check. A refusal rolls back, and data and the
migration version stay unchanged. Without the guard, an older center would update
only the mirror and the Ookla engine row of a non-Ookla primary node.

Up and down both recreate a missing `schedules` mirror and leave existing mirrors
untouched. Up copies the primary engine schedule and down copies the Ookla row. The
current center also recreates a missing mirror whenever it writes or replaces an
engine schedule, so a missing mirror can always be repaired.

### Procedure

1. Confirm that version 41 is the latest applied migration. Run the down target
   only in that case. Otherwise roll back later versions first by their own steps.
2. Record every primary engine, every per-engine server pin and every engine
   schedule, including LibreSpeed schedules.
3. For each non-Ookla primary node, confirm that its latest heartbeat reports Ookla
   as installed. Then switch it to Ookla with the current center and set its Ookla
   schedule. A replacement that omits LibreSpeed deletes the LibreSpeed schedule.
4. Stop the current center binary and every other writer of nodes and schedules.
   Keep all writers stopped from the final checks until down completes.
5. Check again that every primary is Ookla and that version 41 is still latest.
   Then run the make migrate-down target against the verified non-live target.
6. Start the previous compatible center only after down succeeds.

A binary-only rollback is unsupported. Never run an older center against version 41
without first running down as described above.

After upgrading again, restore the recorded primaries, pins and LibreSpeed schedules
through the current center.

Down drops both triggers, both functions and `valid_since`. Reapplying version 41
leaves `valid_since` NULL for every existing row. Ookla-secondary empty-slot
estimates are therefore lost for every sample taken before the rollback. A later
schedule change stamps only the time of that change, so it never restores estimates
for earlier samples. Ookla-primary estimates use the legacy mirror instead of
`valid_since`.
