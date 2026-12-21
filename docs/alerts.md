# Alert rules and event lifecycle

The alert engine is part of the command center. It evaluates each newly stored
result in the same PostgreSQL transaction as ingestion, so a failed evaluation
rolls back both the result and its derived alert state. Duplicate result UUIDs
do not run the hook again.

## Rules and thresholds

The owner API exposes `GET`/`POST /api/alerts/rules` and `GET`/`PUT`/`DELETE
/api/alerts/rules/{id}`. Reads require a signed-in session. Writes also require
same-origin and CSRF checks. Rule creation requires an `Idempotency-Key`; the
same principal, key and normalized body replay the original response for 24
hours. Rule updates and deletes require the current strong `If-Match` ETag.

Numeric measurements are compared with the configured operator and threshold:

- `down_pct` and `up_pct` are the measured Mbps divided by that node's own
  expected Mbps, multiplied by 100. A zero expected value or missing measurement
  cannot match.
- `ping`, `jitter` and `loss` use milliseconds or percent as stored.
- `failed` matches a failed result whose `failureClass` is not `rate_limited`;
  provider rate limits are backoff noise and do not advance the streak.
  `forTests` is the required consecutive count.
- `ip_changed` is a one-shot event for a new newest IP observation. Its required
  form is `op="="`, `value=1`, `forTests=1`.
- `offline` is checked by a periodic job. A node is offline after three enabled
  schedule intervals without a heartbeat; its required rule form is also
  `op="="`, `value=1`, `forTests=1`.

The rule list and editor describe the heartbeat interval in English and
Vietnamese. The API projects the original migration 29 defaults (`offline > 3`
and `ip_changed = 0` with one test) to the required fixed fields on reads.
A read does not rewrite stored rules. An owner saving either rule persists
its canonical form. Writes with invalid thresholds still return 422.

For streak rules, every matching result advances the persisted `alert_state`
row. The event opens on the Nth consecutive match. The first non-match resets
the streak and resolves its active event. The open event ID is stored with the
streak, so a center restart does not create a second event. A rule replacement
resets its streak and resolves any active event before applying the new
configuration. Deleting a rule preserves its history with `ruleId=null`.

A new rule event with effective severity `info` (including an event override)
is acknowledged and resolved at its timestamp. It remains in Activity and
can still notify eligible channels. Acknowledge all clears older unacknowledged
events from Open without deleting them or changing their resolution times.
Acknowledging a critical offline event removes it from Open while the condition
can remain active. Recovery records `resolved_at` independently of acknowledgment.

`GET /api/alerts/events` returns newest first. `state=open` (the default) means
unacknowledged activity and includes resolved events; `state=all` also includes
acknowledged events. `severity` filters the importance (`info`, `warn`, `crit`),
and `page`/`size` provide pagination. `PUT /api/alerts/events/{id}/ack` accepts
`{"acked":true}` to acknowledge or `{"acked":false}` to reopen attention. This
does not change the underlying rule streak. Event writes also require the
current `If-Match` ETag.

## Engine pins, evaluation locking and rollback

A rule may pin `engine` to `ookla` or `librespeed`. An unpinned rule follows
each node's primary engine. `POST` without `engine` creates an unpinned rule.
`PUT` without `engine` keeps the stored pin of the revision named by `If-Match`.
`PUT` with `engine` sets or changes the pin. `null`, `""` and other values
return 422, so the API cannot clear a pin. Channels and event history behave
as for any replacement.

Result evaluation, IP-signal draining and the offline check first take a shared
transaction-level advisory lock in a statement of its own, then lock the rule
rows they matched with `FOR SHARE` until their transaction commits. Replacing
or deleting a rule first takes that advisory lock exclusively and then
`FOR UPDATE` on that one rule. The advisory lock also covers a rule that a
replacement makes eligible (enabling it, changing its engine pin or widening
its nodes), which the evaluation's snapshot did not match and so did not lock.
As a result:

- a replacement waits for evaluations that already read the rule, then resets
  the streak;
- an evaluation that starts during a replacement waits for it, then uses the
  committed configuration with a fresh streak, or skips the rule if it is now
  disabled, deleted or out of scope.

Concurrent evaluations share these locks, and a transaction that already holds
the advisory lock takes it again without waiting. Other rules' rows and streaks
are not locked or changed, although any evaluation that starts during a
replacement waits for that replacement to commit or roll back.

Rollback to the previous release: that API rejects `engine` in rule bodies and
clears the pin whenever it replaces a rule. Before rolling back, count pinned
rules. The query returns only a number:

```sql
SELECT count(*) FROM alert_rules WHERE engine IS NOT NULL;
```

If the count is not zero, list the pinned rules before rolling back. The rule
editor does not show `engine`, so use the owner API: `GET /api/alerts/rules`
includes `engine` only on pinned rules. Read every page and record the `id` and
`name` of each rule that has `engine`. Do not edit or re-save those rules while
the previous release runs. Rollback needs no migration and deletes nothing. The
`engine` column and its values stay, and the next upgrade uses them as stored.

## IP changes and notification handoff

`ipwatch` records newest-only IP changes in `ip_change_signals`. The alert
engine consumes each signal while writing its events, then marks the signal
consumed in the same transaction. Startup and the 15-second background loop
drain pending signals in batches of 100, so a restart or failed transaction
leaves work available for retry. Late IP observations continue to repair
history without creating alerts, as specified in [IP history](ip-history.md).

An event eligible for delivery inserts one `alert_notification_outbox` row keyed
by `event_id` in the same transaction. The row snapshots the configured subset
of selected channels.
JOOST-30 claims pending rows and creates its channel delivery records in its
own transaction before marking a handoff consumed. This is the durable,
deduplicated boundary between deciding that an alert exists and sending it;
external delivery retries belong to JOOST-30.

The offline check runs immediately at startup and every 15 seconds. It uses the
node's last heartbeat, or creation time if the node has never checked in, and
the node's own schedule. Disabled nodes or schedules are not reported offline;
an existing offline event resolves when the node returns or is disabled.

Migration 5 adds rule revisions, active event references, trigger-result
deduplication and the notification outbox. `make migrate-down` removes those
additions while retaining the pre-existing rules, events and streak state. Do
not roll it back while alert outbox rows still need JOOST-30 to consume them.

## Acknowledge all and jobs

`POST /api/alerts/acknowledgements` (CSRF, same origin and an `Idempotency-Key` required) acknowledges every event that is unacknowledged at that moment and answers `202` with `Location: /api/jobs/{id}`. Events that arrive afterwards are untouched. The work is one UPDATE inside a transaction together with its `maintenance_jobs` row, so the job is already `succeeded` when it is returned; a failure records `failed` with a short message (never the database error) and acknowledges nothing. Repeating the request is harmless and creates another job. `GET /api/jobs/{id}` (session) returns `{id, status, error}` for any recorded job.
