# Observability

How to see what the product is doing and be told when something is wrong. The pieces: **Sentry** for errors and panics, **metrics**
on `/metrics`, **logs** on stdout, shipped with the rest to **OpenObserve**, and **alerts** with a runbook (see
[operations.md](operations.md)). Each piece is optional and off until configured; none can stop the product from running.

## Metrics

`GET /metrics` combines the legacy database gauges and an isolated
`github.com/prometheus/client_golang` registry. It does not register anything in
Prometheus's global registry. Responses retain
`text/plain; version=0.0.4; charset=utf-8` and `Cache-Control: no-store`.
When `SPEEDTEST_METRICS_TOKEN` is set, every scrape requires that bearer token,
including loopback requests. Otherwise only direct loopback peers without
`X-Forwarded-For` may scrape. Do not publish this endpoint unauthenticated.
A collection failure returns 503 without a partial successful scrape.

### HTTP, workers, ingestion and database

| Metric | Meaning | Alert / operator use |
|---|---|---|
| `http_requests_total{method,route,status_class}` | Completed requests, including denied requests and recovered panics; status classes such as `2xx`, `4xx`, `5xx`. | Elevated 5xx ratio; unexpected traffic. |
| `http_request_duration_seconds{method,route}` | Request latency histogram in seconds, default Prometheus buckets (0.005 through 10 seconds plus infinity), with `_bucket`, `_sum`, `_count`. | p95 latency from `histogram_quantile(0.95, sum by (le,route) (rate(http_request_duration_seconds_bucket[5m])))`. |
| `http_requests_in_flight` | Requests currently executing, including the current scrape. | Sustained concurrency or saturation. |
| `speedtest_db_pool_acquired_connections` | pgx pool connections held by callers. | Pool exhaustion when approaching max. |
| `speedtest_db_pool_idle_connections` | Immediately available pool connections. | No spare capacity. |
| `speedtest_db_pool_total_connections` | Current pool size including connections being constructed. | Unexpected pool growth. |
| `speedtest_db_pool_max_connections` | Configured pgx connection limit. | Denominator for pool saturation. |
| `speedtest_db_pool_wait_count_total` | Successful acquisitions that had to wait for an empty pool (`EmptyAcquireCount`). | Rising connection contention. |
| `speedtest_db_pool_wait_duration_seconds_total` | Cumulative time spent waiting on those acquisitions (`EmptyAcquireWaitTime`). | Rising wait time per acquisition. |
| `speedtest_job_runs_total{job,status}` | Completed worker passes, `job=retention\|alerts\|notification\|geo_backfill`, `status=success\|error`. Retention counts each Run; alerts and notification count each outer loop pass, including idle passes; geolocation backfill counts each nightly pass. | Repeated worker errors or missing runs. |
| `speedtest_job_last_success_timestamp_seconds{job}` | Unix seconds of last successful pass, initially 0; errors never advance it. Retention skip (keep forever) is successful. Alert success requires both signal draining and offline evaluation; notification success requires every attempted consume/dispatch call to succeed. | `time() - speedtest_job_last_success_timestamp_seconds` exceeding the job interval plus grace; also alert on 0 after startup grace. |
| `speedtest_node_heartbeat_age_seconds{node}` | Seconds since the node heartbeat, -1 if none. | Missing/stale heartbeat (for example >300 s or -1 after enrollment grace). |
| `speedtest_node_last_result_age_seconds{node}` | Seconds since the node's newest result, -1 if none. | Missing results relative to the node's configured schedule. |
| `speedtest_results_ingested_total{status}` | Individual batch items, `status=accepted\|duplicate\|rejected`. Accepted increments after commit, duplicate after replay acknowledgement; validation/conflict/storage failures count rejected. Envelope/auth/rate-limit failures have no item outcomes and are covered by HTTP counters. Earlier committed items remain counted if a later storage error aborts the batch. | Rising rejects; replay storms; ingestion stopping. |
| `speedtest_build_info{version,go_version}` | Constant 1 with linker-stamped center version (`dev` by default) and Go runtime version. | Unexpected build rollout or stale version. |
| `speedtest_geo_lookups_total{provider,outcome}` | Online geolocation attempts, with a finite provider allowlist and outcomes `success`, `not_found`, `error`, or `budget_exhausted`; `freeipapi` also has `pacing_wait`, an attempt the nightly backfill may retry ([pacing](geolocation.md)). | Provider failures, exhausted budgets, and usage trends without IP labels. |

HTTP instrumentation is the outermost `server.NewHandler` layer; its optional
`Options.Telemetry` is nil by default. Request ID, audit, security, logging and
panic handling retain their existing order. Streaming uses ResponseController
unwrapping. Completed requests become visible on the next scrape; a scrape sees
itself in flight, but not yet in the completed counter.

### Cardinality and scrape limits

Route labels are a finite allowlist of documented API paths after replacing UUID
and numeric segments with `{id}`. Exact UI assets and `/` share `ui`; health and
metrics retain their paths. All unknown paths, including arbitrary `/api/...`
scanner paths, share `other`. Query strings never enter labels. HTTP methods are
limited to the nine standard methods plus `other`. Status labels are classes,
not error text. No IP, user, query, secret or result ID is a label.

Per-node gauges read PostgreSQL at scrape time with a three-second timeout and
**at most 200 nodes**, ordered by stable node UUID. The first 200 nodes (enabled
and disabled) are exported; additional nodes are intentionally omitted. Deleted
nodes disappear on the next scrape. Ages of missing timestamps are -1; future
timestamps can produce negative ages other than -1. Use fleet-level legacy
gauges for larger fleets or change this explicit limit after capacity review.
Pool counters are cumulative within this process; process restart resets them,
as it does for HTTP, ingestion and worker counters. Worker success timestamps
are process-local and reset to 0 on restart. Instrumentation does not change
scheduling, draining, retries, transactions or notification behavior.

### Preserved fleet gauges

All names and values below remain unchanged; they are read from PostgreSQL at
scrape time and retain their existing missing-value conventions.

| Metric | Meaning | Alert / operator use |
|---|---|---|
| `speedtest_nodes_enabled` | Enabled node count. | Fleet inventory changes. |
| `speedtest_nodes_offline` | Enabled nodes without a heartbeat in five minutes. | Offline nodes. |
| `speedtest_last_result_age_seconds` | Age of newest fleet result, -1 if none. | Ingestion stopped. |
| `speedtest_results_total` | Stored results (gauge, despite the historical name). | Unexpected data loss/growth. |
| `speedtest_notification_outbox_pending` | Alert events awaiting delivery creation. | Stuck outbox. |
| `speedtest_notification_deliveries_pending` | Pending notifications. | Delivery backlog. |
| `speedtest_notification_deliveries_failed` | Stored deliveries with status failed, from exhausted retries or terminal rejections. | Failed notification transport. |
| `speedtest_notification_oldest_pending_age_seconds` | Oldest pending delivery age, 0 if none. | Delivery latency. |
| `speedtest_notification_deliveries_overdue` | Pending deliveries whose next attempt is more than the delivery grace (default 10 min) in the past; held messages and future retries do not count. | Notifier stuck. |
| `speedtest_notification_oldest_submitted_age_seconds` | Seconds since the earliest first submission among submitted deliveries, 0 if none; a lower bound for rows submitted before migration 00047. | Delayed delivery receipts. |
| `speedtest_notification_delivery_failures_total` | Counter of transitions into failed; deleting failed rows does not lower it. | Failed notification transport. |
| `speedtest_notification_delivery_uncertain_total` | Counter of transitions into uncertain. | Outcome unknown at the provider. |
| `speedtest_alerts_open` | Currently active rule/node alert states. | Unresolved fleet alerts. |

### Runtime and process collectors

The default Go and process collectors export the following families. Summaries
also expose `_sum`/`_count`; build and runtime information is diagnostic rather
than a separate paging alert. These are the default collector families for the
pinned client version on Linux; platform-specific process availability can vary.

| Metric | Meaning | Alert / operator use |
| `go_gc_duration_seconds` | A summary of the wall-time pause (stop-the-world) duration in garbage collection cycles. | Runtime/process saturation or restart diagnosis. |
| `go_gc_gogc_percent` | Heap size target percentage configured by the user, otherwise 100. This value is set by the GOGC environment variable, and the runtime/debug.SetGCPercent function. Sourced from /gc/gogc:percent. | Runtime/process saturation or restart diagnosis. |
| `go_gc_gomemlimit_bytes` | Go runtime memory limit configured by the user, otherwise math.MaxInt64. This value is set by the GOMEMLIMIT environment variable, and the runtime/debug.SetMemoryLimit function. Sourced from /gc/gomemlimit:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_goroutines` | Number of goroutines that currently exist. | Runtime/process saturation or restart diagnosis. |
| `go_info` | Information about the Go environment. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_alloc_bytes` | Number of bytes allocated in heap and currently in use. Equals to /memory/classes/heap/objects:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_alloc_bytes_total` | Total number of bytes allocated in heap until now, even if released already. Equals to /gc/heap/allocs:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_buck_hash_sys_bytes` | Number of bytes used by the profiling bucket hash table. Equals to /memory/classes/profiling/buckets:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_frees_total` | Total number of heap objects frees. Equals to /gc/heap/frees:objects + /gc/heap/tiny/allocs:objects. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_gc_sys_bytes` | Number of bytes used for garbage collection system metadata. Equals to /memory/classes/metadata/other:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_heap_alloc_bytes` | Number of heap bytes allocated and currently in use, same as go_memstats_alloc_bytes. Equals to /memory/classes/heap/objects:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_heap_idle_bytes` | Number of heap bytes waiting to be used. Equals to /memory/classes/heap/released:bytes + /memory/classes/heap/free:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_heap_inuse_bytes` | Number of heap bytes that are in use. Equals to /memory/classes/heap/objects:bytes + /memory/classes/heap/unused:bytes | Runtime/process saturation or restart diagnosis. |
| `go_memstats_heap_objects` | Number of currently allocated objects. Equals to /gc/heap/objects:objects. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_heap_released_bytes` | Number of heap bytes released to OS. Equals to /memory/classes/heap/released:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_heap_sys_bytes` | Number of heap bytes obtained from system. Equals to /memory/classes/heap/objects:bytes + /memory/classes/heap/unused:bytes + /memory/classes/heap/released:bytes + /memory/classes/heap/free:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_last_gc_time_seconds` | Number of seconds since 1970 of last garbage collection. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_mallocs_total` | Total number of heap objects allocated, both live and gc-ed. Semantically a counter version for go_memstats_heap_objects gauge. Equals to /gc/heap/allocs:objects + /gc/heap/tiny/allocs:objects. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_mcache_inuse_bytes` | Number of bytes in use by mcache structures. Equals to /memory/classes/metadata/mcache/inuse:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_mcache_sys_bytes` | Number of bytes used for mcache structures obtained from system. Equals to /memory/classes/metadata/mcache/inuse:bytes + /memory/classes/metadata/mcache/free:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_mspan_inuse_bytes` | Number of bytes in use by mspan structures. Equals to /memory/classes/metadata/mspan/inuse:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_mspan_sys_bytes` | Number of bytes used for mspan structures obtained from system. Equals to /memory/classes/metadata/mspan/inuse:bytes + /memory/classes/metadata/mspan/free:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_next_gc_bytes` | Number of heap bytes when next garbage collection will take place. Equals to /gc/heap/goal:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_other_sys_bytes` | Number of bytes used for other system allocations. Equals to /memory/classes/other:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_stack_inuse_bytes` | Number of bytes obtained from system for stack allocator in non-CGO environments. Equals to /memory/classes/heap/stacks:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_stack_sys_bytes` | Number of bytes obtained from system for stack allocator. Equals to /memory/classes/heap/stacks:bytes + /memory/classes/os-stacks:bytes. | Runtime/process saturation or restart diagnosis. |
| `go_memstats_sys_bytes` | Number of bytes obtained from system. Equals to /memory/classes/total:byte. | Runtime/process saturation or restart diagnosis. |
| `go_sched_gomaxprocs_threads` | The current runtime.GOMAXPROCS setting, or the number of operating system threads that can execute user-level Go code simultaneously. Sourced from /sched/gomaxprocs:threads. | Runtime/process saturation or restart diagnosis. |
| `go_threads` | Number of OS threads created. | Runtime/process saturation or restart diagnosis. |
| `process_cpu_seconds_total` | Total user and system CPU time spent in seconds. | Runtime/process saturation or restart diagnosis. |
| `process_max_fds` | Maximum number of open file descriptors. | Runtime/process saturation or restart diagnosis. |
| `process_network_receive_bytes_total` | Number of bytes received by the process over the network. | Runtime/process saturation or restart diagnosis. |
| `process_network_transmit_bytes_total` | Number of bytes sent by the process over the network. | Runtime/process saturation or restart diagnosis. |
| `process_open_fds` | Number of open file descriptors. | Runtime/process saturation or restart diagnosis. |
| `process_resident_memory_bytes` | Resident memory size in bytes. | Runtime/process saturation or restart diagnosis. |
| `process_start_time_seconds` | Start time of the process since unix epoch in seconds. | Runtime/process saturation or restart diagnosis. |
| `process_virtual_memory_bytes` | Virtual memory size in bytes. | Runtime/process saturation or restart diagnosis. |
| `process_virtual_memory_max_bytes` | Maximum amount of virtual memory available in bytes. | Runtime/process saturation or restart diagnosis. |

### Verification

`internal/center/telemetry` parses actual text scrapes and checks isolated
registries, counts, histograms, in-flight requests, all documented routes, scanner
cardinality, collector failures, node deletion, missing values and the 200-node
cap. `TestOperationalMetricsEndToEndIntegration` runs an authenticated ingestion,
replay, invalid-item, heartbeat and operator scrape flow through a real HTTP
listener and the guarded worktree PostgreSQL database. Worker integration tests
assert success and error observations. `TestOperationalMetricsCombinedAndOutermost`
checks legacy values, content type and recovered panic counting.

Run the serial database suites only after verifying the configured worktree DB:
`go test -race -p 1 -tags integration ./...`. Browser UI behavior is unchanged;
shared JOOST-45/48 scenarios continue to cover node and result flows. No schema
migration or configuration default is added by telemetry. To disable it in an
embedded server, omit `Options.Telemetry`; keep the legacy Metrics source.

## Who alerts on what

| Layer | Tool | Examples | Delivery |
| --- | --- | --- | --- |
| System | Prometheus, Alertmanager, Loki, Grafana (monitor VM) | container or edge down, certificate expiry, 5xx rate, latency, database pool, stuck background loops, host and container metrics | Alertmanager template to Telegram |
| Application | Speedtest's own alert engine | node offline, failed tests in a row, speed below expected, IP change, bandwidth budget | Speedtest to Telegram, Slack, e-mail or webhook (Settings > Notifications) |
| Errors and logs | Sentry, OpenObserve | exceptions, request logs, dashboards | Sentry issue alerts; OpenObserve search and dashboards |

Do not add application rules to Prometheus: the speed and node rules belong to Speedtest alert rules.

## Error tracking (Sentry)

The center and the agent send unexpected errors and panics to Sentry when `SPEEDTEST_SENTRY_DSN` is set; with it empty nothing is sent
and nothing changes.

| Variable | Meaning |
|---|---|
| `SPEEDTEST_SENTRY_DSN` | the project DSN (treat it as a secret; never log it) |
| `SPEEDTEST_SENTRY_ENVIRONMENT` | environment tag; default `APP_ENV`, then `production` |
| `SPEEDTEST_SENTRY_SAMPLE_RATE` | 0 to 1, default 1 (every error) |

Release is the build version (`make release VERSION=...`, `main.version`), so a new deployment shows up as a new release. Every event
carries the tag `component=center|agent`.

**What is reported:** panics (HTTP handlers, the agent), HTTP answers of 500 or more (grouped by method, route template and status, so a
broken endpoint is one issue, not thousands), failed iterations of the background loops (`loop=alerts|notifications|retention`), and the
agent stopping after a lifecycle failure. Failed speed tests are not reported: they are product data, handled by alert rules.

**What is never sent:** request bodies, query strings, cookies, headers, user identity, client IP addresses, breadcrumbs, host name. Text
in messages is scrubbed of passwords and tokens (`password=...`, `Bearer ...`, node tokens), e-mail addresses and IPv4 addresses
(`internal/shared/errtrack`, unit-tested). Route labels come from a fixed vocabulary, so scanners cannot create new issue groups.

**Set it up:** in Sentry create a project "Speedtest" (platform Go) and copy its DSN into the center's `.env`/service environment and,
if you want agent errors too, into each agent's environment (`SPEEDTEST_SENTRY_DSN`). In Sentry add an alert rule "new issue" to your
channel. The center logs `error tracking is on` (never the DSN) at startup, or `error tracking is off` with the reason.

### Reconcile failed agent configuration requests

Choose the same release and time window for logs, Sentry and metrics. In OpenObserve, count completed requests by
numeric status. This includes older access logs that recorded a failure at INFO. If the stream has only one of the two
fields, use that field in place of both occurrences of `coalesce(route, path)`.

```sql
SELECT coalesce(route, path) AS endpoint, status, count(*) AS n
FROM speedtest_logs
WHERE method = 'GET'
  AND coalesce(route, path) = '/api/agent/config'
  AND status >= 500
GROUP BY coalesce(route, path), status
ORDER BY status;
```

Match the log's `request_id` to the Sentry event context `http_outcome.request_id`. Keep it out of tags, fingerprints
and metric labels. The center generates a separate correlation ID for diagnostics when the caller supplies its own ID.

To investigate the `X-Request-ID` reported for a failed response, narrow the search by time, release, method,
route and status. Look for the reported value in `request_id` and its lowercase hexadecimal SHA-256 digest
in `response_id_sha256`. Compute the digest with `printf '%s' "$REPORTED_ID" | sha256sum`.

Server-generated IDs appear in `request_id`. When the caller supplies the ID, only its digest appears, on the
failure log line and on any `request panic recovered` line. A panic after a streamed response has already started
keeps the first status and leaves no failure line; its access line and panic line share one `request_id` and
carry the digest instead of the raw ID and path. For a 5xx, use the corresponding `request_id` to find the Sentry
outcome event (`http_outcome.request_id`). A panic exception event carries only route and method, so match it by
time, release, route and method. Callers can reuse values, including
values from unrelated requests. A digest match alone cannot establish identity or uniqueness. Report multiple
candidates as ambiguous. If you find no match, check the response status, log delivery and retention.

A `GET /api/nodes` or `GET /api/results` is left uncommitted, and is not sent to Sentry, only when that request's own
context is canceled (`r.Context().Err() == context.Canceled`): the client closed the connection, or a sibling bootstrap
request aborted it. Its log line is INFO, message `http request`, with the fixed `stage=store`, `reason=canceled`,
`method`, `route`, `release`, `duration_ms`, an opaque `request_id`, and `status` (`0` when the handler committed none).
A caller-supplied response ID appears only as `response_id_sha256`. The line has no path, query, address, payload or
error text. A store `context.Canceled` while that request context is still live is a dependency failure: HTTP 500,
`reason=dependency`, and it is exported. A deadline (`reason=deadline`) or another store failure (`reason=dependency`)
on those two reads remains a 500 outcome and is still exported. Other routes keep their existing problem responses.

Use `stage` and `reason` to distinguish authentication, store and encoding failures. A legacy row without a matching
event ID needs independent evidence before assigning a cause.

Count `error_tracking` values separately. Disabled tracking produces `disabled`, and a full queue produces `dropped`.
For `queued`, wait for delivery and count missing matches separately. Check sampling and collector health. Count
each completed HTTP request once even if a panic also generated an exception event.

For a controlled check, run `go test ./internal/center/server -run 'TestAC1(ServerErrorOutcomesCorrelateAcrossLogEventsAndMetrics|HealthyConditionalConfigRecordsNoOutcome)Integration$' -count=1`.
The store, encoding and authentication failures produce three correlated outcomes. The 304 control adds none.
For a local replay with no other traffic and no counter resets, the change in
`http_requests_total{method="GET",route="/api/agent/config",status_class="5xx"}` should equal three.

## Logs and metrics in OpenObserve

`deploy/observability` ships both to OpenObserve with Vector and creates the dashboard and alert rules.

| Piece | File | What it does |
|---|---|---|
| Shipping | `vector.yaml` | reads the JSON log lines of the center, agents and the probe from Docker (swap in the `journald` source for a systemd install) and scrapes `/metrics` every 30 s; logs go to the stream `speedtest_logs` (fields `level`, `msg`, `request_id`, `method`, `path`, `status`, `duration_ms`, `service`, `node`), metrics to Prometheus streams named like the metric. It carries Vector unit tests (`vector test`) |
| Runner | `observe.sh` | `env` writes a template `vector.env` (mode 0600, git-ignored) to fill in, `up` starts Vector, `probe` starts the probe (its `probe_id` is computed on the host), `probe-id` prints that id for a one-shot run, `probe-status` (prints only the known diagnostic fields of the last probe lines as bounded JSON, never a raw log line or legacy `target`; each field is validated against what `probe.sh` emits: HTTP status 0 or 100-599, bounded non-negative integer timings, `null` kept where the probe emits it, closed `outcome`/`stage`/`curl_family`/`cert_status` enums, a 12-hex `probe_id`; a value that does not fit is not printed and its name is listed in `invalid_fields`), `probe-down`, `status`, `down` (see "Public and internal probes") |
| Probe | `probe.sh` | once a minute: `/readyz` status and time, days until the TLS certificate expires, free disk %, as one JSON log line |
| Provisioning | `provision_openobserve.py` | idempotent; creates the dashboard "Speedtest overview" (13 panels) and 17 alert rules; dry run by default, legacy `--apply`/`--verify` for non-production alerts and `--dashboard-only` for the production dashboard; needs `OPENOBSERVE_USER`/`OPENOBSERVE_PASSWORD` for `--apply` and `--verify` (a dedicated user in production, never printed) |

```bash
sg docker -c "deploy/observability/observe.sh env"      # then fill in deploy/observability/vector.env
sg docker -c "deploy/observability/observe.sh up"
sg docker -c "deploy/observability/observe.sh probe"   # repeat per named PROBE_CONTAINER, see "Public and internal probes"
python3 deploy/observability/provision_openobserve.py --env-file deploy/observability/vector.env --apply --dashboard-only
```

### Public and internal probes

`observe.sh probe` runs one probe container. `PROBE_CONTAINER` selects its name and must be one of `speedtest-probe` (the default, as
before), `speedtest-probe-public` or `speedtest-probe-internal`; any other value, including an empty one, is refused before Docker is
called. Each command starts, inspects or removes only that container, so both probes can run side by side:

```bash
PROBE_CONTAINER=speedtest-probe-public   PROBE_URL=https://speedtest.example.test sg docker -c "deploy/observability/observe.sh probe"
PROBE_CONTAINER=speedtest-probe-internal PROBE_URL=http://127.0.0.1:18090         sg docker -c "deploy/observability/observe.sh probe"
PROBE_CONTAINER=speedtest-probe-public sg docker -c "deploy/observability/observe.sh probe-status"
PROBE_CONTAINER=speedtest-probe-public sg docker -c "deploy/observability/observe.sh probe-down"
```

`status` and `down` without the `probe-` prefix act on the Vector container only, and `OBSERVE_CONTAINER` may not be set to a probe name.

### Dashboard probe panels

Panel 10 counts observed HTTP 200, no-reply and non-200 responses separately for each target and `probe_id` in the selected range, so a
healthy internal target cannot mask a failing public one. Panel 13 is the detailed per-target table: probe log lines observed in the selected range, counted per target and outcome, with
lines from before the `outcome` field shown as `unknown (no outcome logged)`. It never infers scheduled probes that logged nothing, so
a missing line is invisible there; the separate 24-hour paired ledger is the complete record of scheduled probes. Panel 11 draws
certificate days only from probe lines with `cert_days >= 0` (the internal HTTP probe reports -1); disk free is unchanged.

Panels 10 and 13 show a target only when it is a label the current probe emits (`scheme://host[:port]`, host = the requested name ASCII-lower-cased with `a-z 0-9 . _ -` kept exactly, or
bracketed IPv6, port in canonical decimal) or the literal `invalid` (the operator cue for an unusable `PROBE_URL`). Any other historical value, such
as a raw legacy `PROBE_URL` with userinfo, path or query, is grouped under `unsafe or legacy target (hidden)` and never displayed.

The probe never edits a host to make it fit: an empty label (leading, trailing or double dot), a label over 63 characters or a host over 253 characters is `invalid_target` with no request, so `my_host` and `myhost`, or `a..b` and `a.b`, are never one alert target. `:00080` and `:80` are the same target and the same request.

The probe rejects (`target=invalid`, `outcome=invalid_target`, no request) any `PROBE_URL` containing `@` after the authority ends at the first `/`, `?` or `#`, such as `https://user:12/x@host`: that form is ambiguous with malformed userinfo and is never retargeted. Userinfo before the first `/`, `?` or `#` is validated before it is stripped: exactly one `@`, non-empty user, and only unreserved, percent-encoded or sub-delimiter characters (whitespace, quotes, brackets or a second `@` give `invalid_target`, e.g. `http://u@@host`). Well-formed userinfo is still accepted and stripped; `@` in a path, query or fragment is rejected conservatively.

### Probe identity (`probe_id`)

`target` is a privacy-safe label (`scheme://host[:port]`) and deliberately omits the base path, so two probes on one origin under
different base paths, or one named probe whose `PROBE_URL` path was changed, share the same `target`. Every probe line therefore also
carries `probe_id`: the first 12 lower-case hex digits of an HMAC-SHA256 over the named probe's normalized active configuration
(`PROBE_NAME`, scheme, lower-cased host, canonical port, base path without trailing slashes, `PROBE_TIMEOUT`, `PROBE_INTERVAL`,
`PROBE_DATA_DIR`), keyed with a host-local secret. `observe.sh` computes it on the trusted host (`probe.sh -config` prints the
canonical message into a pipe, `probe_id.py` applies Python 3's built-in `hmac`; `python3` is already required by `probe-status` and the
provisioning script) and passes **only the 12 digits** to the container as `-e PROBE_ID=`. The container gets no key, no key mount and
no changed `--user`; `probe.sh` computes nothing and only checks the shape. Properties:

- **Deterministic.** The same named probe with the same configuration and key has the same id after every restart, so its failure streak
  (two failures from one id) continues across a restart. `observe.sh probe-id` prints the id for the current `PROBE_URL` and
  `PROBE_CONTAINER`, so a one-shot run is
  `env -u PROBE_TIMEOUT -u PROBE_DATA_DIR PROBE_ID=$(deploy/observability/observe.sh probe-id) sh deploy/observability/probe.sh` with the
  same `PROBE_URL`, and gives the same id as the container. The host's `PROBE_TIMEOUT` and `PROBE_DATA_DIR` are not passed to the
  container, so `observe.sh` hashes the container's defaults (5 s, `/`), not the host's values. A one-shot `probe.sh` would still read
  those two variables from the shell, so the invocation unsets them: otherwise it would run with another timeout or disk path under
  the id of the default configuration, and two different executed configurations would share one `probe_id`.
- **Different where it must be.** Another base path on the same origin, another container name, or any changed setting above is
  another id; a changed probe starts a new partition and its predecessor's failures stay in the rule until they leave the alert window.
- **Keyed, outside the repository.** The key is 32 random bytes as 64 hex digits in `$XDG_STATE_HOME/speedtest/probe-id.key` (default
  `~/.local/state/speedtest/probe-id.key`; override with an absolute `OBSERVE_PROBE_KEY_FILE`). It is created on first use (fsynced private temporary file in the same directory, published with a no-replace link, so concurrent first
  callers end with one key and a failed write leaves none), mode 0600, in a 0700 directory, and is refused when it is inside the repository (also through a link), is a link, is not owned by
  the caller, is not mode 0600, does not hold exactly 64 lower-case hex digits, or sits in a directory others can write. It never appears in
  an argument, environment, log, `probe-status` output or the line, and an unkeyed hash of the URL is never used (a guessable path could be
  recovered by enumeration). Back it up like `vector.env`. **Rotation:** delete or replace the file and run `observe.sh probe` again;
  every probe gets a new id (one alert streak restarts, the old ids age out of the retention).
  **Unattended service or cron:** the default path follows `XDG_STATE_HOME`/`HOME`, so a unit or cron job that runs with a different
  `HOME` (or none) would silently create a second key and rotate every probe id. Set an explicit stable absolute `OBSERVE_PROBE_KEY_FILE`
  outside the source tree instead (for example `/var/lib/speedtest-observe/probe-id.key`): the directory must be owned by the user that runs
  `observe.sh`, not group or world writable (it is created 0700 if missing), and the file is mode 0600 owned by that user. Include it in the
  host backup like `vector.env`; losing or replacing it rotates every id as above. Keep the default per-user path for interactive use,
  and use the same path for `probe`, `probe-id` and every named probe on the host.
- **Fail closed.** If the key cannot be created or read, the configuration cannot be read, `python3` is missing, or no id comes out,
  `observe.sh probe` exits 1 **before** `docker rm`, so the running probe stays and nothing falls back to a shared id.
- **No unkeyed record.** `probe.sh` run without a valid `PROBE_ID` writes no record and exits 2 (also with `-loop`), so two direct
  one-shot runs on one origin can no longer be conflated.

The two per-probe alert rules (`speedtest-probe-unreachable`, `speedtest-readyz-failing`) partition by `(target, probe_id)`: a 200 from
one probe never clears another probe's failures, and the dashboard panels 10 and 13 label each row `target [probe_id]`. Rows written
before the field existed have no `probe_id`; they form the one explicit partition `legacy`, which is history only (no new row can be
unkeyed, see above) and ages out of the retention. The random ids written by the previous revision are valid 12-hex ids: they stay separate partitions and age out
too. A `probe_id` that is not exactly 12 lower-case hex digits, including the literal `legacy`, is left out of the alert rows and shown
as `hidden` on the panels. OpenObserve rejects a rule on a field the stream does not have yet, so the rules and panels need at least
one fresh probe line that carries `probe_id` before production alert reconciliation.

### Alert notification rows

`speedtest-probe-unreachable` and `speedtest-readyz-failing` set the OpenObserve alert `row_template` to `[{target} probe={probe_id} failures={n}] `, one
per affected probe, and the Telegram and webhook destination templates end with `{rows}`. Other alerts have an empty row template, so
`{rows}` renders empty for them. Rendering was checked in unit tests and a disposable OpenObserve v1.1.2 loopback; production delivery is not verified.

**Rollout order.** (1) Reinstall the sanitized current probe in **every** running probe container, one `PROBE_CONTAINER` at a time: for each of `speedtest-probe` (default), `speedtest-probe-public` and `speedtest-probe-internal` that is running, re-run `PROBE_CONTAINER=<name> PROBE_URL=<URL> observe.sh probe`, taking each `<URL>` from the trusted deployment configuration used to launch that named probe, in the order default, public, internal. Do not copy or print raw legacy probe logs or `docker inspect` output to find it: they may contain userinfo. An unqualified `observe.sh probe` replaces only `speedtest-probe`, so it never updates the public or internal container. (2) Run `PROBE_CONTAINER=<name> observe.sh probe-status` for every active named probe and do not continue until each of them prints a fresh valid observed result: `target` is a safe `scheme://host[:port]` label (neither `invalid` nor `hidden`), `outcome` is not `invalid_target`, `probe_id` is 12 lower-case hex digits, and the line has no `invalid_fields` and is not `unparsed`. A failed observation such as `connect_failed` or `dns_failure` is a valid observed result: it proves the probe is checking. A sanitized `invalid` row is not accepted: it is a stop-and-fix condition, not proof of monitoring, because that probe checks nothing. A URL that worked before can be rejected after the replacement (for example an `@` in its path), which silently loses coverage, and the `probe-target-invalid` alert is not guaranteed to be installed and routed at this point (a dashboard-only apply creates no alerts). Fix the `PROBE_URL` in the trusted deployment configuration, replace that probe again, and repeat this step; a probe still logging old lines, a `hidden` target (a legacy or unsafe label) or an `unparsed` entry blocks it too. `probe-status` requires Python 3 on the Docker host; its lines are bounded (over 4096 characters, deeply nested or malformed lines print only `unparsed`), and a value that does not fit the probe contract is never printed, only its field name in `invalid_fields`. (2b) A fresh local result is not enough: OpenObserve must also hold a fresh row for **each** active probe, matched by its own `(target, probe_id)`. Take the `target` and `probe_id` that step 2 printed for every active probe and run, once per cutover (read-only, no fault is injected, credentials come from the 0600 env file and never reach argv or the output):

```bash
python3 -I deploy/observability/check_probe_rows.py --env-file deploy/observability/vector.env \
  --expect https://speedtest.example.test=0a1b2c3d4e5f --expect http://127.0.0.1:18090=f5e4d3c2b1a0   # add --window-minutes N (1-60, default 5) if needed
```

Replace both example IDs with the fresh `probe_id` values from step 2, and add one `--expect` for every active probe. The example IDs are fictional and should report `MISSING` against a real stream.

It prints one `ok` or `MISSING` line per expected pair and exits 0 only when every pair has a row in the window. One row of another probe, or any row of the stream, never satisfies a different probe: a `MISSING` line (or a non-zero exit, including an unreachable OpenObserve) blocks the cutover, so do not apply the per-probe rules until that probe's row arrives (check Vector with `observe.sh status`, then repeat). Do not provoke a failure in production to produce a row. (3) Only then finish the remaining checks in [Production alert provisioning](#production-alert-provisioning) and use `--production-alerts --apply` to create these alerts. The two probe alert rows exclude `invalid` and every target that is not a safe label,
so legacy unsafe targets are hidden on the panels and left out of alert rows until the old samples age out of the log retention. The
safe-target regex passed unit tests and an isolated OpenObserve v1.1.2 `re_match` query with safe and unsafe historical labels.
Production alert delivery is unverified.

#### Legacy non-production provisioning behavior

Legacy `--apply` and `--verify` are for a development, staging or test alert installation only. Production follows [Production alert provisioning](#production-alert-provisioning); its missing streams stop preflight before any alert write.

OpenObserve only accepts an alert on a stream that already exists, so a legacy run before any data arrives creates the dashboard and skips
every rule. Run the provisioning again once the streams exist. A few minutes after the first data is enough: the script lists anything
it still has to skip, creates the rules that were waiting, and updates a rule whose definition changed instead of adding a second copy.
A second run with the same configuration makes no changes. The dashboard, destinations, templates and rules keep their IDs, and a rule
whose definition changed is updated in place under the same ID. A dashboard that differs from the definition is replaced: the script
creates the new one first and then deletes the old dashboards with the same title in its folder, so the dashboard gets a new ID. Other
dashboards are not touched. When a list or an existing object cannot be read completely, the script changes nothing for that part and
exits non-zero. A missing stream is different: its rules are listed as waiting and do not make the run fail. When OpenObserve holds more
than one rule with the same name, the script leaves every copy as it is and exits non-zero. Delete the extra copy in OpenObserve and run
again. For non-production, run legacy `--verify` after legacy `--apply`. Production uses `--production-alerts --verify` as described below. Neither check proves that an alert reached anyone.

Legacy `--verify` compares the non-production installation with the `ALERTS` list in `provision_openobserve.py` (it does not keep a second list). It prints
every rule that is missing, disabled, pointed at a destination that does not exist, or still on `speedtest-unrouted`. The command exits
non-zero when any of those is true, and zero when every defined rule is present, enabled and routed to a destination that exists. It
only reads.

### Production alert provisioning

Use the internal SSH administration path to the production OpenObserve loopback listener and
an owner-only env file with its explicit loopback URL, dedicated Speedtest organization
identifier, `OPENOBSERVE_ENVIRONMENT=production`, OpenObserve credentials and the one
approved HTTPS webhook or Telegram route. Install and validate the intended destination and
template separately before using this command. Confirm the production organization receives
production telemetry exclusively. These rules evaluate the entire stream in their organization.
Preflight rejects staging or untagged data in the streams over the largest rule window.

Before applying, verify the protected ingestion rollout (JOOST-312), the scheduled SQL
evaluator proof (JOOST-301) and the authorized configuration backup and restore rehearsal
(JOOST-190). Use the Center build and process identifiers from the ingestion proof and the
safe target and probe ID of every active probe. The newest Center build observation must
identify that exact build and process, with no competing source at the same timestamp.
Repeat `--expect` for each probe pair.

```bash
python3 deploy/observability/provision_openobserve.py --env-file "$alert_env" \
  --production-alerts --center-revision "$approved_revision" --center-instance "$center_instance" \
  --expect "$public_probe_pair" --expect "$internal_probe_pair"
```

The plan reads each installed rule and the approved route, validates the input streams and
their fresh production observations, and reports missing, drifted, and matching rules.
An invalid input or ambiguous inventory exits nonzero. After reviewing the plan and receiving
rollout authorization, rerun it with `--apply --backup "$new_private_backup"`. The installer
reads back the alert-only snapshot before its first write. It updates drifted alerts by ID,
renames the legacy transport rule in place when present and creates missing alerts. It verifies
the final rules and their route and prints the write count. Confirm that an identical repeat
apply prints `alert writes: 0`.

Use `--production-alerts --verify` with the same env file to read back exact alert definitions
and routes without needing current producer measurements. A missing or drifted rule exits
nonzero. Retain the reviewed revision, rule IDs and API inventory, and record the controlled
alert receipt with the intended receiver before closing the rollout.

Run one authorized reconciliation at a time. If a write fails, the command attempts scoped
recovery and returns a failure even when the previous configuration was recovered. If recovery
is incomplete or the command is interrupted, stop further applies. Use the private backup
snapshot and journal to confirm each current alert ID and body. Restore updated alerts under
their original IDs. Remove new alerts only when the journal confirms their creation and the
current record matches the planned definition. Resolve any unacknowledged write by inspection
before editing live state. Verify the restored inventory against the scoped backup.

Legacy alert `--apply` requires `OPENOBSERVE_ENVIRONMENT=development`, `staging` or
`test` to be explicitly set. An absent, unknown or production value stops before any
dashboard, destination or alert write. Production uses `--production-alerts --apply`;
the separate `--dashboard-only` flow remains available for its dashboard. For a
staging alert installation, use its own environment file and an explicit marker:

```bash
OPENOBSERVE_ENVIRONMENT=staging python3 deploy/observability/provision_openobserve.py --env-file "$staging_alert_env" --apply
```

### Alerts

Seventeen rules, each linked to a runbook entry in [operations.md](operations.md#runbook):

| Alert | Fires when | Runbook |
|---|---|---|
| speedtest-probe-unreachable | same target gives two unanswered probes in 3 min since its latest HTTP reply | probe-unreachable |
| speedtest-readyz-failing | same target answers `/readyz` with two non-200 responses in 5 min since its latest HTTP 200 | readyz-failing |
| speedtest-probe-target-invalid | the probe logged `outcome=invalid_target` (unusable `PROBE_URL`, or curl exit 3) in the last 5 min; a separate configuration alert, one qualifying log line is enough | probe-target-invalid |
| speedtest-5xx-rate | more than 0.05 server errors per second for 5 min | server-errors |
| speedtest-error-burst | 20 or more ERROR log lines in 5 min | server-errors |
| speedtest-latency-p95 | p95 request latency above 1 s for 10 min | slow-requests |
| speedtest-no-results | newest result older than 2 h | no-results |
| speedtest-nodes-offline | any node without a heartbeat for 10 min | nodes-offline |
| speedtest-notifications-failing | a delivery moved to failed in 15 min (failure counter) | notifications-stuck |
| speedtest-notifications-stuck | a pending notification more than 10 min past its retry time (held and scheduled retries excluded) | notifications-stuck |
| speedtest-notifications-receipt-delayed | a submitted notification without a receipt for more than 10 min | notifications-receipt-delayed |
| speedtest-notifications-uncertain | a delivery outcome became uncertain in 15 min | notifications-uncertain |
| speedtest-db-pool-exhausted | pool 90% used for 5 min | database-pool |
| speedtest-job-stale | a loop that runs continuously (alerts, notifications) has not succeeded for 15 min | background-jobs |
| speedtest-daily-job-stale | a loop that runs once a day (retention, geolocation backfill) has not succeeded for 26 h | background-jobs |
| speedtest-disk-low | under 15% disk free | disk-space |
| speedtest-certificate-expiring | certificate expires in under 14 days | certificate-expiry |

**Probe outcomes and the two alert families.** Each probe line carries a bounded `outcome` (`ready`, `unready`, `http_other`, `dns_failure`,
`dns_timeout`, `connect_failed`, `connect_timeout`, `post_connect_timeout`, `tls_failure`, `response_timeout`, `transfer_timeout`,
`invalid_target`, `unknown`), a `stage` and a `curl_family`. `connect_failed` is every curl exit 7, a refused connection included: curl
gives no portable OS error number, so the probe does not guess a refusal from curl's error text and there is no `connect_refused` outcome.
Use `stage=connect` with `curl_family=connect` to find these lines.

`invalid_target` means the probe could not build its request (an unusable `PROBE_URL`, logged with `target=invalid` and no request sent, or
curl exit 3). It is kept out of the transport/HTTP outage rules (`speedtest-probe-unreachable`, `speedtest-readyz-failing`) so a
misconfiguration is never reported as the center being down. It has its own scheduled rule, `speedtest-probe-target-invalid`: a SQL query
that returns one row (`outcome`, `stage`, `curl_family`; never the target or a URL) per qualifying probe line in the last 5 minutes. It is
deliberately not an aggregate, because OpenObserve v1.1.2 compares the threshold (1) with the number of rows the query returns, and it
searches the `alerts` event type like the other probe rules. It clears by itself five minutes after the probe stops logging
`invalid_target`. The rule is created by `--apply` under a new name; no existing rule, ID, name or threshold changes, and the
`speedtest-center-down` to `speedtest-probe-unreachable` rename is unchanged.

**Where alerts go.** OpenObserve needs a destination for every alert. Give `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_ID` (or
`SPEEDTEST_ALERT_WEBHOOK_URL`) to the provisioning script and run it again: it creates the destination and points every rule at it. Until
then the rules use the placeholder destination `speedtest-unrouted` (a public address that ignores the call, because OpenObserve refuses
private hosts): they are evaluated and their state shows in OpenObserve, but nothing reaches a person. The script prints a warning in
that case, and `--verify` exits non-zero while any rule still points there. Sentry issue alerts are configured in Sentry (see above)
and are independent of this.
