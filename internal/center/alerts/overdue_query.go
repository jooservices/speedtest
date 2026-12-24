package alerts

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// slotSegmentCTE exposes every segment with tz, the zone schedules.Quiet.Contains would use: the stored
// zone when PostgreSQL knows it, otherwise UTC, so an empty or invalid zone never raises a SQL error.
// The zone list is read once per statement; seg is inlined so segment probes stay index backed.
const slotSegmentCTE = `tzn AS MATERIALIZED (SELECT name FROM pg_timezone_names),
seg AS NOT MATERIALIZED (SELECT g.*, COALESCE(z.name, 'UTC') AS tz FROM measurement_slot_segments g
	LEFT JOIN tzn z ON z.name = g.timezone)`

// slotLocalClockSQL is the local wall clock HH:mm of result r's slot in segment s's zone. AT TIME ZONE
// resolves DST for the instant exactly like time.In, and the C collation makes HH:mm compare numerically.
const slotLocalClockSQL = `to_char(to_timestamp(r.slot_minute * 60) AT TIME ZONE s.tz, 'HH24:MI') COLLATE "C"`

// slotEligibleSQL restricts result r to a scheduled result that is valid for segment s: not manual, of the
// segment revision, on its interval/offset grid, inside the segment and at or after its first confirmation,
// not received before its slot, outside quiet hours and not covered by a skip of its revision. Quiet uses the
// schedules.Quiet.Contains semantics: disabled unless both ends are set, start inclusive, end exclusive and
// wrapping past midnight when start is not before end. Disabled quiet compares only text, never casts.
const slotEligibleSQL = `
	AND r.manual IS FALSE AND r.slot_revision = s.config_revision AND s.first_confirmed_at IS NOT NULL
	AND r.slot_minute * 60 >= extract(epoch FROM s.first_confirmed_at)
	AND (s.effective_to IS NULL OR r.slot_minute * 60 < extract(epoch FROM s.effective_to))
	AND (r.slot_minute - s.offset_minutes) % s.interval_minutes = 0
	AND r.received_at >= to_timestamp(r.slot_minute * 60)
	AND NOT (s.quiet_start <> '' AND s.quiet_end <> '' AND CASE
		WHEN s.quiet_start COLLATE "C" < s.quiet_end COLLATE "C"
		THEN ` + slotLocalClockSQL + ` >= s.quiet_start AND ` + slotLocalClockSQL + ` < s.quiet_end
		ELSE ` + slotLocalClockSQL + ` >= s.quiet_start OR ` + slotLocalClockSQL + ` < s.quiet_end END)
	AND NOT EXISTS (SELECT 1 FROM measurement_slot_skips k WHERE k.node_id = r.node_id AND k.engine = r.engine
		AND k.revision = r.slot_revision AND k.from_minute <= r.slot_minute AND k.through_minute >= r.slot_minute)`

// slotFleetSQL reads every current segment that is confirmed or has an open episode, together with that
// episode, the earliest fresh eligible recovery result and whether a skip of the episode revision covers the
// episode slot. measured counts only results received by the evaluation time that are eligible for the
// historical segment their slot fell in. Recovery needs a result eligible for the current segment, after
// the episode slot, received after the episode opened, within grace of its slot and not after the
// evaluation time. $1 is the grace in seconds and $2 the evaluation time. Every probe is index backed.
const slotFleetSQL = `WITH ` + slotSegmentCTE + `
SELECT g.node_id::text, g.engine, g.config_revision, g.interval_minutes, g.offset_minutes,
	g.quiet_start, g.quiet_end, g.timezone, g.effective_from, g.first_confirmed_at,
	(g.schedule_enabled AND g.node_enabled AND n.enabled),
	EXISTS (SELECT 1 FROM results r JOIN seg s ON s.node_id = r.node_id AND s.engine = r.engine
		WHERE r.node_id = g.node_id AND r.engine = g.engine AND r.slot_minute IS NOT NULL
			AND r.slot_minute <= floor(extract(epoch FROM $2::timestamptz) / 60)::bigint
			AND r.received_at <= $2::timestamptz` + slotEligibleSQL + `),
	e.due_minute, COALESCE(e.revision, ''), rec.id::text,
	EXISTS (SELECT 1 FROM measurement_slot_skips k WHERE k.node_id = e.node_id AND k.engine = e.engine
		AND k.revision = e.revision AND k.from_minute <= e.due_minute AND k.through_minute >= e.due_minute)
FROM measurement_slot_segments g
JOIN nodes n ON n.id = g.node_id
LEFT JOIN measurement_slot_episodes e ON e.node_id = g.node_id AND e.engine = g.engine AND e.closed_at IS NULL
LEFT JOIN LATERAL (SELECT r.id FROM results r
	JOIN seg s ON s.node_id = r.node_id AND s.engine = r.engine AND s.effective_to IS NULL
	WHERE r.node_id = e.node_id AND r.engine = e.engine AND r.slot_minute > e.due_minute
		AND r.slot_minute <= floor(extract(epoch FROM $2::timestamptz) / 60)::bigint
		AND r.received_at > e.opened_at
		AND r.received_at <= LEAST($2::timestamptz, to_timestamp(r.slot_minute * 60) + make_interval(secs => $1))` +
	slotEligibleSQL + `
	ORDER BY r.slot_minute, r.received_at, r.id LIMIT 1) rec ON true
WHERE g.effective_to IS NULL AND (g.first_confirmed_at IS NOT NULL OR e.node_id IS NOT NULL)`

// slotOpenSQL opens one episode per candidate, stamped opened_at = $6 (the evaluation time), only while the
// current segment still has the candidate revision, is enabled, confirmed at or before the due slot and has
// the slot on its grid, so a candidate made stale by a schedule edit never opens. It is still skipped when a
// result eligible for the current segment for the due slot or a later slot was received by $6, or a skip
// explains the slot. The untargeted DO NOTHING absorbs both the key and the open-episode index, so only the
// RETURNed rows are winners.
const slotOpenSQL = `WITH ` + slotSegmentCTE + `,
c (node_id, engine, due_minute, revision, kind) AS (
	SELECT * FROM unnest($1::text[]::uuid[], $2::text[], $3::bigint[], $4::text[], $5::text[]))
INSERT INTO measurement_slot_episodes (node_id, engine, due_minute, revision, kind, opened_at)
SELECT c.node_id, c.engine, c.due_minute, c.revision, c.kind, $6::timestamptz FROM c
JOIN measurement_slot_segments g ON g.node_id = c.node_id AND g.engine = c.engine AND g.effective_to IS NULL
	AND g.config_revision = c.revision AND g.schedule_enabled AND g.node_enabled
	AND g.first_confirmed_at IS NOT NULL AND c.due_minute * 60 >= extract(epoch FROM g.first_confirmed_at)
	AND (c.due_minute - g.offset_minutes) % g.interval_minutes = 0
JOIN nodes n ON n.id = c.node_id AND n.enabled
WHERE NOT EXISTS (SELECT 1 FROM results r
		JOIN seg s ON s.node_id = r.node_id AND s.engine = r.engine AND s.effective_to IS NULL
		WHERE r.node_id = c.node_id AND r.engine = c.engine AND r.slot_minute >= c.due_minute
			AND r.slot_minute <= floor(extract(epoch FROM $6::timestamptz) / 60)::bigint
			AND r.received_at <= $6::timestamptz` + slotEligibleSQL + `)
	AND NOT EXISTS (SELECT 1 FROM measurement_slot_skips k WHERE k.node_id = c.node_id AND k.engine = c.engine
		AND k.revision = c.revision AND k.from_minute <= c.due_minute AND k.through_minute >= c.due_minute)
ON CONFLICT DO NOTHING
RETURNING node_id::text, engine, due_minute, revision, kind`

// slotCloseSQL closes one exact open episode. Only the transaction whose update returns a row emits.
const slotCloseSQL = `UPDATE measurement_slot_episodes
SET closed_at = GREATEST($5::timestamptz, opened_at), closed_reason = $6, recovery_result_id = NULLIF($7, '')::uuid
WHERE node_id = $1::text::uuid AND engine = $2 AND due_minute = $3 AND revision = $4 AND closed_at IS NULL
RETURNING kind, opened_at, COALESCE(alert_event_id::text, ''), notified_channels`

// slotSuppressSQL closes episodes whose schedules were removed, or all episodes when the fleet event is disabled.
const slotSuppressSQL = `UPDATE measurement_slot_episodes e
SET closed_at = GREATEST($1::timestamptz, e.opened_at), closed_reason = 'suppressed'
WHERE e.closed_at IS NULL AND ($2::boolean OR NOT EXISTS (
	SELECT 1 FROM measurement_slot_segments g
	WHERE g.node_id = e.node_id AND g.engine = e.engine AND g.effective_to IS NULL))
RETURNING e.node_id::text, e.engine, e.kind, e.due_minute, e.opened_at, COALESCE(e.alert_event_id::text, ''), e.notified_channels`

const slotNodeOffSQL = `SELECT node_id::text FROM notification_event_node_settings
WHERE event_key = $1 AND node_id = ANY($2::text[]::uuid[]) AND NOT enabled`

// slotRow is one current segment with its open episode, as read by slotFleetSQL, plus the due slot D.
type slotRow struct {
	node, engine, revision    string
	interval, offset          int
	quietStart, quietEnd, tz  string
	from                      time.Time
	confirmed                 *time.Time
	active, measured, excused bool
	epDue                     *int64
	epRevision                string
	recID                     *string
	nodeOn, hasDue, quiet     bool
	due                       int64
}

// slotCandidate is one episode to open, or one that was opened.
type slotCandidate struct {
	node, engine, revision, kind string
	due                          int64
}

// closedEpisode is an episode closed by this transaction, with what the alerting layer needs to resolve it.
type closedEpisode struct {
	node, engine, kind, eventID string
	due                         int64
	opened                      time.Time
	notified                    []string
}

func loadSlotRows(ctx context.Context, tx pgx.Tx, now time.Time, grace time.Duration) ([]slotRow, error) {
	rows, err := tx.Query(ctx, slotFleetSQL, grace.Seconds(), now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (slotRow, error) {
		var r slotRow
		err := row.Scan(&r.node, &r.engine, &r.revision, &r.interval, &r.offset, &r.quietStart, &r.quietEnd, &r.tz,
			&r.from, &r.confirmed, &r.active, &r.measured, &r.epDue, &r.epRevision, &r.recID, &r.excused)
		return r, err
	})
}

// loadOverdueNodeOffs returns the nodes whose test.overdue override is disabled, in one batched read.
func loadOverdueNodeOffs(ctx context.Context, tx pgx.Tx, rows []slotRow) (map[string]bool, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.node)
	}
	q, err := tx.Query(ctx, slotNodeOffSQL, overdueEventKey, ids)
	if err != nil {
		return nil, err
	}
	disabled, err := pgx.CollectRows(q, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	off := make(map[string]bool, len(disabled))
	for _, id := range disabled {
		off[id] = true
	}
	return off, nil
}

// closeEpisode closes the row's open episode for reason and reports whether this transaction won.
func closeEpisode(ctx context.Context, tx pgx.Tx, row *slotRow, reason, resultID string, now time.Time) (closedEpisode, bool, error) {
	ep := closedEpisode{node: row.node, engine: row.engine, due: *row.epDue}
	err := tx.QueryRow(ctx, slotCloseSQL, row.node, row.engine, ep.due, row.epRevision, now, reason, resultID).
		Scan(&ep.kind, &ep.opened, &ep.eventID, &ep.notified)
	if errors.Is(err, pgx.ErrNoRows) {
		return ep, false, nil
	}
	return ep, err == nil, err
}

func suppressEpisodes(ctx context.Context, tx pgx.Tx, now time.Time, all bool) ([]closedEpisode, error) {
	rows, err := tx.Query(ctx, slotSuppressSQL, now, all)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (closedEpisode, error) {
		var e closedEpisode
		err := row.Scan(&e.node, &e.engine, &e.kind, &e.due, &e.opened, &e.eventID, &e.notified)
		return e, err
	})
}

// insertEpisodes runs slotOpenSQL for all candidates and returns only the rows this transaction inserted.
func insertEpisodes(ctx context.Context, tx pgx.Tx, cands []slotCandidate, now time.Time) ([]slotCandidate, error) {
	n := len(cands)
	nodes, engines, revisions, kinds := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	dues := make([]int64, n)
	for i, c := range cands {
		nodes[i], engines[i], dues[i], revisions[i], kinds[i] = c.node, c.engine, c.due, c.revision, c.kind
	}
	rows, err := tx.Query(ctx, slotOpenSQL, nodes, engines, dues, revisions, kinds, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (slotCandidate, error) {
		var c slotCandidate
		err := row.Scan(&c.node, &c.engine, &c.due, &c.revision, &c.kind)
		return c, err
	})
}
