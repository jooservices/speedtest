# Application notifications

Speedtest sends product notifications through Telegram, e-mail, Slack and generic
webhooks. Application events stay in the application layer; Prometheus,
Alertmanager, Loki and Grafana are not notification transports
([`guides/notification-layers.md`](../guides/notification-layers.md)). The
catalog in `internal/center/catalog` is the source for event keys, defaults,
channels, thresholds and channel templates. PostgreSQL stores owner overrides.

## Acknowledging alerts in Activity

Alerts → Activity opens with Acknowledgement set to Only unacknowledged, so an
incident that was acknowledged earlier and is still ongoing is hidden. To find
it, set Ongoing to Only ongoing and Acknowledgement to Only acknowledged.
Choose Acknowledged or not to see every alert, and keep Any importance and
Any ISP to avoid narrowing the list further. Use Previous page and Next page to
move through the results. The line between them shows the page, the number of
pages and how many alerts match. Rows keep their current Ongoing or Resolved
status, which can still change after an alert is acknowledged.

To acknowledge everything that matches the current filters, the owner selects
Acknowledge all. Speedtest first checks which unacknowledged alerts match,
without changing anything, and shows Acknowledge matching alerts? with the
number found. If none match, it says so and nothing changes. Cancel closes the
dialog without changes. One confirmation covers at most 500 alerts, newest
first; when more match, the dialog shows the total, says the first 500 are
acknowledged now, and Acknowledge all can be repeated for the rest. The confirm
button, for example Acknowledge 12, acknowledges only the alerts listed in that
dialog, never alerts that start matching later. Before sending, Speedtest
rechecks that Activity still shows the same filters; if they changed, the
dialog closes without changes. The command center then acknowledges only the
listed alerts that are still unacknowledged and still match, and the message
reports the result, for example 12 alerts acknowledged, or 10 of 12 alerts
acknowledged when the others changed elsewhere. If the command center runs an
older version that cannot check a selection first, Acknowledge all shows an
error and acknowledges nothing; update the command center or acknowledge alerts
one at a time with Acknowledge. Confirmed alerts are marked
acknowledged. This action sends no notifications through any channel. Acknowledge
all is unavailable when no alerts are unacknowledged or when Acknowledgement is
set to Only acknowledged. Viewers can use the filters and pages but do not see
Acknowledge all, Acknowledge or Reopen.

## Event catalog and settings

Settings → Notifications lists each event and lets the owner set its global
enabled state, severity, channels, thresholds, cooldown, repeat interval and
maintenance window. For node-scoped events such as `test.success`, the owner can
also switch delivery off for an individual node; a node switch cannot re-enable
an event that is globally off. Changes to event settings and templates create
audit entries.

| Category | Events |
| --- | --- |
| Availability | `node.offline`, `node.online`, agent update and version events |
| Tests | `test.failed`, `test.recovered`, `test.success`, `test.manual_finished` |
| Quality | download, upload, ping, jitter and loss alerts; `quality.recovered`; `quality.drop_vs_median` |
| Network | `network.ip_changed`, `network.isp_changed`, `network.server_differs` |
| Bandwidth | 80%/100% budget, projected over-budget and widened/paused schedule events |
| Security | new sign-in IP, failed-login burst, password change, API-token creation and 2FA change |
| Platform | delivery escalation, retention completion and completed export |
| Digests | daily and weekly period summaries plus the monthly ISP report |

The default quality limits are download below 65% of expected, upload below
40%, ping above 30 ms, jitter above 10 ms and loss above 2%. Each quality alert
uses two consecutive observed measurements by default. Failed or rate-limited
tests do not count as a recovery measurement. Existing owner alert rules retain
their thresholds and scope on upgrade. A later edit to an alert rule takes
precedence over an older event threshold override.

`test.success` is enabled by default and can be disabled globally or per node.
Success and quality messages include the measured download, upload, ping, jitter
and loss, each configured limit, and whether the measurement is within that
limit. A failed-test message includes its classified failure reason. Recovery
messages include the alert onset in the owner's time zone and the elapsed time.
The node-online event reports the offline duration. When `test.manual_finished`
is enabled, a provider-limited manual test emits one `test.manual_finished`
event that shows its classified reason. Delivery respects the configured
channels and quiet hours, and the test does not affect failure or recovery
streaks.

Bandwidth budget events use the event's `monthly_gb` threshold and its `percent` threshold (the share of the budget that raises the event; default 80 for the first event and 100 for the second, so any share can be chosen). Set a positive
value in Settings to enable each budget calculation; a zero or missing budget
does not emit a budget event. Usage is derived from successful/degraded result
byte counts per node and engine in the current calendar month. `bandwidth.interval_widened`
is emitted when a node schedule interval increases or the schedule is paused.
Daily and weekly digest e-mail includes every node's success and failure counts
and average download and upload speeds, with one e-mail delivery per period.
Telegram includes those same per-node details. Large summaries are split into
numbered parts, each with its own retryable event and delivery; all parts and
the completed-period marker are committed in one transaction. Every final
Telegram `sendMessage` text stays within 4096 UTF-16 units after HTML escaping.
Custom Telegram templates retain each part's full details: the renderer adds
the summary when `{summary}` is absent and uses a bounded part template if the
custom rendering exceeds the provider limit. A Telegram part retry does not
resend other successful parts or the e-mail. A dashboard link is optional; if
present, dispatch validates it against the current `Settings.CenterURL` and
regenerates the current safe route. Digest details never rely on the rolling
dashboard to reconstruct their completed period.

Empty periods receive a clear no-results message. The `digest.daily` and
`digest.weekly` events use their configured templates and event settings, and
queue only enabled, configured Telegram and e-mail destinations through the
transactional notification outbox. Disabled events or missing destinations
complete silently without an event or delivery. A populated period whose
`Settings.CenterURL` is invalid at completion also completes silently. The
outbox entries and completed-period marker are committed together, preventing
late results or later settings changes from queuing that period again. The
monthly ISP report remains separate.

For immediate events, cooldown/repeat settings suppress duplicate delivery for
the configured interval while keeping each event in the event history. Offline
alerts remain tracked in the open-alert list even when delivery is suppressed;
the repeat interval controls reminder deliveries without leaving duplicate open
alerts behind. Critical events bypass quiet hours when the corresponding quiet
hours setting is enabled.

## Templates

The owner can edit one template per event and channel, preview it with sample
data, or reset it to the catalog default. Unknown, malformed and unsupported
placeholders are rejected when saving or previewing. Webhook templates may use
valid JSON object syntax around placeholders.

Common placeholders include `{node}`, `{event}`, `{severity}`, `{value}`,
`{expected}`, `{pct}`, `{threshold}`, `{download}`, `{upload}`, `{ping}`,
`{jitter}`, `{loss}`, their `*_limit` and `*_ok` values, `{server}`, `{isp}`,
`{ip}`, `{old_ip}`, `{city}`, `{since}`, `{duration}`, `{count}`, `{link}`,
`{center}`, `{failure_reason}`, `{engine}`, `{old_interval}`, `{new_interval}`,
`{format}`, and `{severity_icon}`. Each event exposes only its supported tokens.

Channel rendering is specific to the transport:

- Telegram sends HTML; dynamic values are HTML-escaped and include a severity icon.
- E-mail and Slack send plain text.
- Webhooks receive a JSON object. A non-JSON body is wrapped as `{"text":"…"}`.

The template API uses the existing owner session. Write requests require a
same-origin `Origin` and CSRF token.

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/api/notifications/events` | List the effective catalog settings |
| `GET`, `PATCH` | `/api/notifications/events/{key}` | Read or update an event |
| `GET`, `PUT` | `/api/notifications/events/{key}/nodes/{id}` | Read or set a node override |
| `GET`, `PUT` | `/api/notifications/templates/{key}/{channel}` | Read or save a template |
| `POST` | `/api/notifications/templates/{key}/{channel}/previews` | Render sample data |
| `POST` | `/api/notifications/templates/{key}/{channel}/resets` | Remove the override |
| `POST` | `/api/notifications/events/{key}/tests/{channel}` | Queue a sample event delivery |

## Channel setup

Enable a channel in Settings with `notify.<channel>.on`. E-mail `to` is one
mailbox. Telegram `to` is the numeric chat ID. Slack and webhook `to` must be
empty; put the destination URL in the write-only `secret`. Telegram's secret is
the bot token. E-mail's secret is the SMTP password. Credentials and destination
URLs are never returned by the API. Disabled or incomplete channels return 422
when a test delivery is requested.

E-mail can use the shared development Mailpit without authentication. For an
authenticated SMTP server, set the username in `.env` and the password in
Settings. SMTP upgrades to STARTTLS when advertised; Go refuses plaintext SMTP
authentication except on localhost.

The center reads these `.env` values (defaults are in `.env.example`):

| Variable | Default | Purpose |
| --- | --- | --- |
| `SPEEDTEST_SMTP_ADDR` | `127.0.0.1:11025` | SMTP address |
| `SPEEDTEST_SMTP_FROM` | `speedtest@example.com` | Sender mailbox |
| `SPEEDTEST_SMTP_USER` | empty | Optional SMTP username |
| `SPEEDTEST_TELEGRAM_URL` | `https://api.telegram.org` | Telegram API origin; trusted gateway override |
| `SPEEDTEST_TELEGRAM_SERVICE_URL` | empty | Shared Telegram notifications API origin; set with the next two values to enable alert handoff |
| `SPEEDTEST_TELEGRAM_SERVICE_KEY` | empty | Producer API key; keep in the deployment secret store |
| `SPEEDTEST_TELEGRAM_SERVICE_DESTINATION_ID` | empty | Destination UUID granted to the producer |

### Shared Telegram notification service pilot

Register a bot, destination and Speedtest producer in the shared service, grant that producer access to the destination, then set all three `SPEEDTEST_TELEGRAM_SERVICE_*` variables. Telegram alerts remain controlled by the existing Telegram channel's On switch. New delivery rows pin their transport when created. Existing rows keep the direct Bot API path after shared mode is enabled, so retain the old bot token and chat ID until all legacy pending deliveries have drained. New shared-service rows do not need either credential in Speedtest. This adapter covers alert delivery rows, including test notifications; the monthly report's separate transport is outside this pilot.

The worker commits the rendered text, destination UUID and a hash binding the service URL to its producer key before submitting. It then commits a separate marker that a POST may occur, so a crash before or after the HTTP call cannot falsely imply no send. It uses the delivery UUID as the idempotency key on every POST retry for at most 23 hours. A later destination setting does not change a pending row. A changed service URL or producer key holds that row until the original configuration is restored. A `202` response is **submitted**, not sent. The worker polls the returned receipt and records `sent` only for `delivered`. A remote `uncertain` outcome or missing receipt remains visible as `uncertain` for operator investigation; it is never automatically resent. The 23-hour window stays inside the service's minimum one-day metadata retention setting.
Speedtest clears its local message text once the service returns a receipt or the outcome becomes terminal; pending submissions retain it for exact replay. The worker checks the channel's On switch before each first POST or retry. A known API rejection (such as missing producer permission) remains `pending` with an actionable HTTP status and can retry after the original producer access is restored. A network or server error remains retryable. After 23 hours, a row with no committed POST marker is `failed`; one that may have been posted is `uncertain` for operator investigation. Repeated service failures and final failed or uncertain outcomes generate the existing delivery-failing escalation for alert deliveries.

For rollback, stop the Speedtest worker, inspect and resolve shared-service `pending`, `submitted` and `uncertain` rows, then remove all three service variables and restart. Shared-service rows are held if service configuration disappears; restore configuration to resume them. Do not requeue these rows through the old Bot API because the service may already have accepted them. New rows use the direct Bot API path when the feature is disabled.

SMTP sends plain UTF-8 text. A final 250 response after DATA means the relay
accepted the message. A later disconnect or rejected QUIT does not trigger
another attempt. Inbox delivery remains unconfirmed. A rejection or a lost
connection before that response leaves the delivery eligible for retry.

Telegram uses `sendMessage`; Slack and JSON
webhooks receive `{"text":"…"}`. Redirects are refused, non-2xx HTTP responses
fail, and Telegram also requires `ok:true`. Each attempt has a ten-second
deadline. Logs and API responses contain neither credentials nor raw provider
responses.

## Delivery and operations

When `APP_KEY` enables Settings, the center starts the notification worker. It
drains up to 100 outbox/delivery pairs, then waits one second. Workers may run
concurrently; row locks with `SKIP LOCKED` prevent simultaneous claims. Alert
rules snapshot only currently configured selected channels into
`alert_notification_outbox`. If none are configured, the alert event remains in
history without an outbox or delivery row. Catalog events create an
`alert_events` history row and use the same durable outbox. Disabled or
cooldown-suppressed events remain in history without an outbox delivery. One
logical delivery is created per event and channel.

For direct transports, each retry reads current channel enablement and credentials,
so an operator can repair Settings before retry. Pending deliveries retry after
1, 2, 4, 8, 16, 32, then 60 minutes (capped); after 24 hours they become terminal
`failed` without another send. Success becomes `sent`. A process crash after
direct provider acceptance but before the database commit can cause a duplicate.
For the shared Telegram service, Speedtest persists its plain-text payload before
submission and reuses the same idempotency key for POST retries. Its `submitted`
status means accepted by the service; only a `delivered` receipt becomes `sent`.
An unknown remote outcome stays `uncertain` for manual investigation.

- `POST /api/notifications/test/{channel}` queues a channel test and returns 202
  with a `Location` such as `/api/notifications/deliveries/{id}`.
- `GET /api/notifications/deliveries` lists recent deliveries. `page` defaults
  to 1; `size` defaults to 25 and accepts 1–100; optional `event` filters by
  alert-event UUID, `status` by `pending`, `submitted`, `sent`, `failed` or `uncertain`, and `channel` by
  `email`, `telegram`, `slack` or `webhook`. Filters combine and keep newest-first
  pages and totals. Unknown values, repeated filter parameters and malformed query
  encoding return 422; a malformed filter is rejected before the list is read.
  Pages are capped at 1,000,000.
- `GET /api/notifications/deliveries/{id}` reads safe delivery metadata. The
  message body and credentials are not exposed; the retry schedule appears
  only as `nextAttemptAt` (see Reading delivery diagnostics).

Poll the returned `Location` modestly, such as once per second. The routes use
the owner rate limiter. Worker storage failures log a fixed, secret-free message;
provider failures are recorded as `notification attempt failed`, and expiry as
`delivery expired after 24 hours`. Inspect the delivery API, correct Settings,
and allow the next retry before expiry. Do not edit consumed outbox rows to retry.

Settings → Notifications → Quiet hours delays non-critical alert deliveries
between the configured times in the owner's time zone. The window may cross
midnight. Events are recorded immediately and the worker checks again every
minute. Test messages ignore quiet hours. “Critical alerts are still delivered”
is on by default. Both quiet-hour endpoints must be set or both left empty; a
delivery expires after 24 hours, so the quiet window should be shorter.

### Reading delivery diagnostics

Use the center logs and owner delivery history together. Each failed attempt
produces one warning. `notification delivery abandoned` records a terminal
failure, including expiry without another send. `notification delivery uncertain`
requires checking the receiver before any manual intervention. A service
submission produces one informational entry. Waiting for a receipt does not
repeat that entry. Quiet hours produce debug entries. A shared-service configuration or preparation
hold warns once until its stored reason text changes or work resumes. A
quiet-hours hold in between replaces that text, so the hold warns again once
quiet hours end. On the direct path, a disabled channel, a missing destination
or a missing credential is not a hold. It is recorded as a failed attempt and
warns on every retry.

Use `channel`, `created_at`, `attempt`, and `last_attempt` to compare records.
An attempt count includes service requests and receipt polls. A hold or expiry
does not increment it. A direct-path configuration failure
(`channel_configuration`) does increment it. It is recorded as a failed attempt
with backoff and escalation, even though no provider was contacted. If `recorded=false`, persistence failed and the worker
cannot confirm a new status or retry time. A `record_failed` warning means
the worker could not persist a provider result. Verify the receiver before
intervening, since the provider may already have accepted the message.
A failed transport keeps its own phase code even if the write also fails.
When present, `status` is the committed outcome. For a pending or submitted
row, `next_attempt_at` is the next eligible check in UTC. The oldest pending
age gauge includes scheduled waits.
A large age alone does not prove that a retry was missed.

Owner delivery history exposes the same schedule as `nextAttemptAt`. This is a
UTC timestamp for a `pending` or `submitted` delivery, and `null` for every
other status. `holdReason` is `quiet_hours` only when the worker recorded that a
`pending` delivery is being held by quiet hours. In all other cases it is
`null`. That includes configuration holds, non-pending statuses and rows
recorded before the field existed, where the reason is unknown. Never infer a
quiet-hours hold from the clock, the configured window or the `error` code.
While a delivery is held, `nextAttemptAt` is the worker's next check, not the
end of quiet hours.

Owner history adds an overdue hint to a `pending` or `submitted` row when its
`nextAttemptAt` is more than 600 seconds in the past. That is the operational
threshold for a missed check, and it is separate from the row's age. The
comparison uses the viewing device's clock, and the hint says so. A skewed
clock can add or hide the hint, so confirm with the center logs. A timestamp
exactly 600 seconds old, a future timestamp, or a missing or invalid one never
shows the hint.

A quiet-hours hold records the delivery as `pending`, keeps the attempt count
and the earlier `last_attempt`, and sets the next check one minute later. It
does not change escalation or sending, and it does not postpone expiry: for the
shared Telegram service, the 23-hour submission window is checked before quiet
hours.

For the shared Telegram service, the quiet-hours check runs only in two places,
each after the expiry check:

- while preparing a `pending` row that has no stored service text, before the
  channel configuration is read and the text is rendered
- before submitting a row that has stored text but no receipt, before the
  channel-enabled check

It does not run when the delivery has no event, when the shared service is not
configured, when the binding is missing or its identity changed, when the row
has expired, or when a receipt is being polled. If checking quiet hours itself
fails, the worker receives that error instead of an outcome, so that check
produces no hold of either kind.

While held, `error` is `notification attempt failed` when an earlier attempt
failed (for the shared Telegram service, only after a recorded service
failure) and `null` otherwise. The specific reason, such as an HTTP
rejection, is in that attempt's warning log; the first attempt after quiet
hours records its own result.

A shared Telegram configuration or preparation hold keeps `holdReason` set to
`null`. Its `error` holds one of four fixed texts instead:

- `Telegram channel is disabled` while the channel is disabled
- `notification preparation unavailable` while preparation is unavailable
- `shared notification service configuration unavailable` while the shared
  notification service is not configured
- `shared notification service identity changed; restore original configuration`
  while the shared notification service configuration differs from the
  original one

These holds keep the attempt count and the earlier `last_attempt`. They are not
failed transport attempts, even after earlier attempts.

The first two holds stay `pending`. The last two keep the row's current
status, so they can appear on `pending` or `submitted` rows.

Each configuration or preparation hold sets its own next check: one hour for
the channel-disabled hold and both shared-service holds, one minute for
preparation unavailable. The channel-disabled and preparation holds are
reached only after the expiry and quiet-hours checks. The two shared-service
holds are checked before expiry and quiet hours, so while either applies the
row is neither expired nor quiet-held.

Owner history never shows the text. It shows the first two as holds only on
`pending` rows. It shows the third as `Held until the notification service is
configured` and the fourth as `Held until the original notification service
configuration is restored`. On a `submitted` row, it adds that a delivery
receipt may still be outstanding. Any other non-blank `error` on a `pending`
row is shown as a retry after a failed attempt.

For `Telegram channel is disabled` and `notification preparation unavailable`,
a quiet-hours hold replaces the text while it lasts, so history then shows
only the quiet-hours hold. When quiet hours end, the next check records the
configuration or preparation hold again if it still applies and the row has
not expired. The two
shared-service holds are checked before quiet hours, so a quiet-hours hold
never replaces their text. Their stored text stays the same for as long as the
hold lasts.

Current servers always include both keys. Clients must accept older payloads
that omit them and treat a missing key as unknown.

The owner-visible `error` field is fixed, safe text, such as
`notification attempt failed` or a shared-service sentence. It is not a phase
code and never identifies the SMTP or HTTP phase. Earlier versions of this page
called it a diagnostic code, which did not match the implementation. The phase
code is the reason on the worker's structured log entry for that attempt.
Owners without log access need an operator to read that entry. Use the log
reason code as follows. For `channel_configuration`,
check channel enablement, destination and credential availability. For SMTP,
check sender and recipient syntax, the endpoint and listener (`smtp_connect`),
then greeting, TLS and authentication. For `smtp_mail`, `smtp_rcpt`,
`smtp_data` or `smtp_body`, compare the relay's sanitized transaction timeline
before assuming non-delivery. For `submission_rejected` or `identity_changed`,
check producer permissions and the original binding.
Never paste addresses, keys, message bodies or provider responses into a ticket.

## Migrations and compatibility

Notification schema changes are additive. The running 1.0.0 center can continue
writing results and alerts: new columns have defaults and new tables are not
required by that binary. Existing migration numbers from develop through 20 are
preserved; notification migrations begin at 21. The event-default migration
adds only missing global alert rules and leaves existing owner rules intact.
Migration 42 adds a nullable `hold_reason` column whose only allowed value is
`quiet_hours`. Existing rows are not backfilled and keep `NULL`, meaning
unknown.

## Verification

Use the worktree `.env` and its disposable database for migrations and integration
tests. Do not run destructive migration or test commands against the live
`speedtest` database. Target package checks during development; the shared CI
gate owns full integration, E2E and UI-coverage runs.

```bash
go test -race ./internal/center/catalog ./internal/center/notify/... ./internal/center/alerts ./internal/center/server ./internal/center/ownerapi -count=1
go test -tags integration -race -run '<focused notification regression>' ./internal/center/notify ./internal/center/alerts ./internal/center/server ./internal/center/ownerapi -count=1
E2E_ONLY=SC-SET-09 node tests/e2e/main.mjs
```

`SC-SET-09` covers global and per-node event settings, template edit, preview and
reset. `SC-SET-04` covers test delivery. The JOOST-78 scenario extends
`SC-SET-09` to edit and restore the consecutive-test threshold for a quality
event.

## IP change text
The default template of `network.ip_changed` says what changed without opening the dashboard: `Now {ip} (was {old_ip}) in {city}. ISP {isp}.`, so every delivered message carries the new and the old address (JOOST-91 added the same text to the alert event, `Changed from <old> to <new>`).
