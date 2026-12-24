// Package measurements reads the scheduled measurement history of one node and engine and
// reconciles every expected slot with the pure rules in package schedules.
package measurements

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jooservices/speedtest/internal/center/schedules"
)

// MaxWindow is the longest window Walk reads.
const MaxWindow = 31 * 24 * time.Hour

const (
	// maxSegments bounds the schedule revisions read for one window.
	maxSegments = 4096
	// maxMinute is the largest slot minute the schema accepts.
	maxMinute = 4223371679
)

// Entry is one expected scheduled slot and its single reconciliation category.
type Entry struct {
	Due        time.Time           `json:"due"`
	State      schedules.SlotState `json:"state"`
	Revision   string              `json:"revision"`
	ResultID   string              `json:"resultId,omitempty"`
	ReceivedAt time.Time           `json:"receivedAt"`
	// Active marks a slot of the current open segment that is enabled, confirmed by its due
	// time and neither in quiet hours nor skipped.
	Active bool `json:"active"`
}

// Coverage summarises a walk. HistoryComplete is false when part of the window has no recorded
// segment; no slots are produced for such spans. Counts always holds all six states.
type Coverage struct {
	HistoryComplete bool                        `json:"historyComplete"`
	Expected        int                         `json:"expected"`
	Counts          map[schedules.SlotState]int `json:"counts"`
}

type segment struct {
	revision  string
	seg       schedules.Segment
	enabled   bool
	open      bool
	confirmed *time.Time
}

type result struct {
	id         string
	outcome    schedules.Result
	receivedAt time.Time
}

// span is an inclusive range of epoch minutes.
type span struct{ from, through int64 }

// segmentsSQL reads every segment overlapping [$3, $4), oldest first.
const segmentsSQL = `
SELECT config_revision, interval_minutes, offset_minutes, schedule_enabled, node_enabled,
       quiet_start, quiet_end, timezone, effective_from, effective_to, first_confirmed_at
FROM measurement_slot_segments
WHERE node_id = $1::uuid AND engine = $2
  AND effective_from < $4
  AND (effective_to IS NULL OR effective_to > $3)
ORDER BY effective_from
LIMIT $5`

// resultsSQL reads, per slot minute, the earliest eligible scheduled result: nonmanual, strictly
// joined to the segment whose revision, span and slot grid contain the minute, received no
// earlier than its slot and no later than now.
const resultsSQL = `
SELECT DISTINCT ON (r.slot_minute)
       r.slot_minute, r.id::text, r.status::text, r.received_at
FROM results r
JOIN measurement_slot_segments s
  ON s.node_id = r.node_id
 AND s.engine = r.engine
 AND s.config_revision = r.slot_revision
 AND s.effective_from <= to_timestamp(r.slot_minute * 60)
 AND (s.effective_to IS NULL OR s.effective_to > to_timestamp(r.slot_minute * 60))
 AND (r.slot_minute - s.offset_minutes) % s.interval_minutes = 0
WHERE r.node_id = $1::uuid AND r.engine = $2
  AND r.slot_minute BETWEEN $3 AND $4
  AND r.manual IS FALSE
  AND r.received_at IS NOT NULL
  AND r.received_at >= to_timestamp(r.slot_minute * 60)
  AND r.received_at <= $5
  AND r.status::text IN ('ok', 'degraded', 'failed')
ORDER BY r.slot_minute, r.received_at, r.id`

// skipsSQL reads skip ranges touching [$3, $4] known by now, ordered for a streaming merge.
const skipsSQL = `
SELECT revision, from_minute, through_minute
FROM measurement_slot_skips
WHERE node_id = $1::uuid AND engine = $2
  AND from_minute <= $4 AND through_minute >= $3
  AND received_at <= $5
ORDER BY revision, from_minute, through_minute`

// Walk reconciles every expected scheduled slot of one node and engine in the half-open UTC
// window [from, to) and passes each, in due order, to yield exactly once. The caller supplies a
// transaction with a consistent view (locks or repeatable read) and bounds the window to at most
// MaxWindow; now must not precede to and grace must be positive. Spans without a recorded
// segment produce no slots and clear Coverage.HistoryComplete. It runs at most three queries
// and its work is O(slots + evidence + segments).
func Walk(ctx context.Context, tx pgx.Tx, node, engine string, from, to, now time.Time, grace time.Duration, yield func(Entry) error) (Coverage, error) {
	from, to, now = from.UTC(), to.UTC(), now.UTC()
	if err := validate(tx, node, engine, from, to, now, grace, yield); err != nil {
		return Coverage{}, err
	}
	segs, complete, err := readSegments(ctx, tx, node, engine, from, to)
	if err != nil {
		return Coverage{}, err
	}
	cov := Coverage{HistoryComplete: complete, Counts: map[schedules.SlotState]int{
		schedules.ReceivedSuccess:     0,
		schedules.ReceivedFailure:     0,
		schedules.ExplainedExclusion:  0,
		schedules.PendingGrace:        0,
		schedules.Missing:             0,
		schedules.InsufficientHistory: 0,
	}}
	lo, hi := ceilMinute(from), ceilMinute(to)-1
	if len(segs) == 0 || lo > hi {
		return cov, nil
	}
	results, err := readResults(ctx, tx, node, engine, lo, hi, now)
	if err != nil {
		return Coverage{}, err
	}
	skips, err := readSkips(ctx, tx, node, engine, lo, hi, now)
	if err != nil {
		return Coverage{}, err
	}
	if err := walkAll(ctx, segs, now, grace, results, skips, &cov, yield); err != nil {
		return Coverage{}, err
	}
	if len(results) != 0 {
		return Coverage{}, errors.New("measurements: a scheduled result matches no expected slot")
	}
	return cov, nil
}

// walkAll walks every segment in order, stopping at the first cancellation or error.
func walkAll(ctx context.Context, segs []segment, now time.Time, grace time.Duration, results map[int64]result, skips map[string][]span, cov *Coverage, yield func(Entry) error) error {
	for _, s := range segs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := walkSegment(s, now, grace, results, skips[s.revision], cov, yield); err != nil {
			return err
		}
	}
	return nil
}

func validate(tx pgx.Tx, node, engine string, from, to, now time.Time, grace time.Duration, yield func(Entry) error) error {
	if err := validateArgs(tx, node, engine, yield); err != nil {
		return err
	}
	return validateWindow(from, to, now, grace)
}

// validateArgs checks the transaction, callback, node and engine.
func validateArgs(tx pgx.Tx, node, engine string, yield func(Entry) error) error {
	switch {
	case tx == nil:
		return errors.New("measurements: a transaction is required")
	case yield == nil:
		return errors.New("measurements: yield is required")
	case node == "":
		return errors.New("measurements: node is required")
	case engine != "ookla" && engine != "librespeed":
		return errors.New("measurements: engine must be ookla or librespeed")
	}
	return nil
}

// validateWindow checks the window bounds, now and grace.
func validateWindow(from, to, now time.Time, grace time.Duration) error {
	switch {
	case !from.Before(to):
		return errors.New("measurements: window start must be before its end")
	case to.Sub(from) > MaxWindow:
		return fmt.Errorf("measurements: window must not exceed %s", MaxWindow)
	case now.Before(to):
		return errors.New("measurements: now must not be before the window end")
	case grace <= 0:
		return errors.New("measurements: grace must be positive")
	case from.Unix() < 60:
		return errors.New("measurements: window starts before the first slot minute")
	case ceilMinute(to)-1 > maxMinute:
		return errors.New("measurements: window ends after the last slot minute")
	}
	return nil
}

// readSegments returns the segments clipped to [from, to) in order and whether they cover the
// whole window. Overlapping segments or an open segment that is not the latest are corrupt.
func readSegments(ctx context.Context, tx pgx.Tx, node, engine string, from, to time.Time) ([]segment, bool, error) {
	rows, err := tx.Query(ctx, segmentsSQL, node, engine, from, to, maxSegments+1)
	if err != nil {
		return nil, false, fmt.Errorf("measurements: read segments: %w", err)
	}
	defer rows.Close()
	var (
		out      []segment
		complete = true
		cursor   = from
		prevEnd  *time.Time
	)
	for rows.Next() {
		r, err := scanSegment(rows)
		if err != nil {
			return nil, false, err
		}
		if len(out) == maxSegments {
			return nil, false, fmt.Errorf("measurements: more than %d segments in the window", maxSegments)
		}
		if err := checkOrder(len(out) > 0, prevEnd, r.effFrom); err != nil {
			return nil, false, err
		}
		s, err := clipSegment(r, from, to)
		if err != nil {
			return nil, false, err
		}
		if s.seg.From.After(cursor) {
			complete = false
		}
		cursor = s.seg.To
		prevEnd = r.effTo
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("measurements: read segments: %w", err)
	}
	if cursor.Before(to) {
		complete = false
	}
	return out, complete, nil
}

// segmentRow is one scanned segmentsSQL row with its times normalised to UTC.
type segmentRow struct {
	revision, quietStart, quietEnd, timezone string
	interval, offset                         int
	scheduleOn, nodeOn                       bool
	effFrom                                  time.Time
	effTo, confirmed                         *time.Time
}

// scanSegment scans the current segmentsSQL row and normalises its times to UTC.
func scanSegment(rows pgx.Rows) (segmentRow, error) {
	var r segmentRow
	if err := rows.Scan(&r.revision, &r.interval, &r.offset, &r.scheduleOn, &r.nodeOn,
		&r.quietStart, &r.quietEnd, &r.timezone, &r.effFrom, &r.effTo, &r.confirmed); err != nil {
		return segmentRow{}, fmt.Errorf("measurements: scan segment: %w", err)
	}
	r.effFrom = r.effFrom.UTC()
	r.effTo = utcPtr(r.effTo)
	r.confirmed = utcPtr(r.confirmed)
	return r, nil
}

// utcPtr returns a UTC copy of t, or nil when t is nil.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// checkOrder rejects a segment that follows an open segment or overlaps its predecessor.
func checkOrder(hasPrev bool, prevEnd *time.Time, effFrom time.Time) error {
	switch {
	case !hasPrev:
		return nil
	case prevEnd == nil:
		return errors.New("measurements: corrupt history: open segment is not the latest")
	case effFrom.Before(*prevEnd):
		return errors.New("measurements: corrupt history: overlapping segments")
	}
	return nil
}

// clipSegment clips a row to [from, to), rejecting empty spans and invalid slot grids.
func clipSegment(r segmentRow, from, to time.Time) (segment, error) {
	segFrom, segTo := r.effFrom, to
	if segFrom.Before(from) {
		segFrom = from
	}
	if r.effTo != nil && r.effTo.Before(segTo) {
		segTo = *r.effTo
	}
	if !segFrom.Before(segTo) {
		return segment{}, errors.New("measurements: corrupt history: empty segment")
	}
	slot := schedules.Slot{Interval: r.interval, Offset: r.offset}
	if err := slot.Validate(); err != nil {
		return segment{}, fmt.Errorf("measurements: corrupt segment: %w", err)
	}
	return segment{
		revision: r.revision,
		seg: schedules.Segment{
			Slot:  slot,
			Quiet: schedules.Quiet{Start: r.quietStart, End: r.quietEnd, Timezone: r.timezone},
			From:  segFrom,
			To:    segTo,
		},
		enabled:   r.scheduleOn && r.nodeOn,
		open:      r.effTo == nil,
		confirmed: r.confirmed,
	}, nil
}

// readResults returns the earliest eligible scheduled result per slot minute in [lo, hi].
func readResults(ctx context.Context, tx pgx.Tx, node, engine string, lo, hi int64, now time.Time) (map[int64]result, error) {
	rows, err := tx.Query(ctx, resultsSQL, node, engine, lo, hi, now)
	if err != nil {
		return nil, fmt.Errorf("measurements: read results: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]result)
	for rows.Next() {
		var (
			minute     int64
			id, status string
			receivedAt time.Time
		)
		if err := rows.Scan(&minute, &id, &status, &receivedAt); err != nil {
			return nil, fmt.Errorf("measurements: scan result: %w", err)
		}
		if minute < lo || minute > hi {
			return nil, fmt.Errorf("measurements: result %s is outside the window", id)
		}
		if _, dup := out[minute]; dup {
			return nil, fmt.Errorf("measurements: more than one result chosen for slot minute %d", minute)
		}
		var outcome schedules.Result
		switch status {
		case "ok", "degraded":
			outcome = schedules.ResultSuccess
		case "failed":
			outcome = schedules.ResultFailure
		default:
			return nil, fmt.Errorf("measurements: result %s has unexpected status %q", id, status)
		}
		out[minute] = result{id: id, outcome: outcome, receivedAt: receivedAt.UTC()}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("measurements: read results: %w", err)
	}
	return out, nil
}

// readSkips returns, per revision, the skip ranges clipped to [lo, hi] and merged into sorted,
// disjoint, non-adjacent spans. Rows arrive ordered, so merging streams without expanding minutes.
func readSkips(ctx context.Context, tx pgx.Tx, node, engine string, lo, hi int64, now time.Time) (map[string][]span, error) {
	rows, err := tx.Query(ctx, skipsSQL, node, engine, lo, hi, now)
	if err != nil {
		return nil, fmt.Errorf("measurements: read skips: %w", err)
	}
	defer rows.Close()
	out := make(map[string][]span)
	for rows.Next() {
		var (
			revision      string
			from, through int64
		)
		if err := rows.Scan(&revision, &from, &through); err != nil {
			return nil, fmt.Errorf("measurements: scan skip: %w", err)
		}
		if through < from {
			return nil, errors.New("measurements: corrupt history: inverted skip range")
		}
		from, through, ok := clipSkip(from, through, lo, hi)
		if !ok {
			continue
		}
		out[revision] = appendSkip(out[revision], from, through)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("measurements: read skips: %w", err)
	}
	return out, nil
}

// walkSegment builds the evidence for every slot of one clipped segment, lets schedules.Reconcile
// classify each slot once and yields the entries. Results it reports are removed from results.
func walkSegment(s segment, now time.Time, grace time.Duration, results map[int64]result, skips []span, cov *Coverage, yield func(Entry) error) error {
	start := alignUp(ceilMinute(s.seg.From), s.seg.Slot)
	evidence := buildEvidence(s, start, skips, results)
	v := &slotVisitor{
		s:        s,
		iv:       int64(s.seg.Slot.Interval),
		next:     start,
		results:  results,
		evidence: evidence,
		cov:      cov,
		yield:    yield,
	}
	err := schedules.Reconcile(s.seg, now, grace, evidence, v.visit)
	if err != nil {
		return err
	}
	if minuteTime(v.next).Before(s.seg.To) {
		return errors.New("measurements: reconciliation ended before the segment end")
	}
	return nil
}

// clipSkip clips a skip range to [lo, hi] and reports whether anything remains.
func clipSkip(from, through, lo, hi int64) (int64, int64, bool) {
	if from < lo {
		from = lo
	}
	if through > hi {
		through = hi
	}
	return from, through, from <= through
}

// appendSkip merges a clipped range into the sorted, disjoint, non-adjacent list.
func appendSkip(list []span, from, through int64) []span {
	if n := len(list); n > 0 && from <= list[n-1].through+1 {
		if through > list[n-1].through {
			list[n-1].through = through
		}
		return list
	}
	return append(list, span{from: from, through: through})
}

// buildEvidence returns the nonzero evidence for every slot of one clipped segment.
func buildEvidence(s segment, start int64, skips []span, results map[int64]result) map[int64]schedules.Evidence {
	iv := int64(s.seg.Slot.Interval)
	idx := sort.Search(len(skips), func(i int) bool { return skips[i].through >= start })
	evidence := make(map[int64]schedules.Evidence)
	for m := start; minuteTime(m).Before(s.seg.To); m += iv {
		for idx < len(skips) && skips[idx].through < m {
			idx++
		}
		e := slotEvidence(s, m, idx < len(skips) && skips[idx].from <= m, results)
		if e != (schedules.Evidence{}) {
			evidence[m] = e
		}
	}
	return evidence
}

// slotEvidence builds the evidence of slot minute m.
func slotEvidence(s segment, m int64, skipped bool, results map[int64]result) schedules.Evidence {
	var e schedules.Evidence
	e.Excluded = !s.enabled || skipped
	e.Unconfirmed = s.confirmed == nil || minuteTime(m).Before(*s.confirmed)
	if r, ok := results[m]; ok {
		e.Result = r.outcome
	}
	return e
}

// slotVisitor turns each reconciled slot of one segment into a yielded entry.
type slotVisitor struct {
	s        segment
	iv, next int64
	results  map[int64]result
	evidence map[int64]schedules.Evidence
	cov      *Coverage
	yield    func(Entry) error
}

// visit checks the slot against the grid, counts it and yields its entry.
func (v *slotVisitor) visit(due time.Time, state schedules.SlotState) error {
	if due.Unix() != v.next*60 {
		return fmt.Errorf("measurements: reconciled slot %s does not match the expected grid", due.Format(time.RFC3339))
	}
	m := v.next
	v.next += v.iv
	if _, ok := v.cov.Counts[state]; !ok {
		return fmt.Errorf("measurements: unknown slot state %q", state)
	}
	e := v.evidence[m]
	entry := Entry{
		Due:      due,
		State:    state,
		Revision: v.s.revision,
		Active:   v.s.open && !e.Excluded && !e.Unconfirmed && !v.s.seg.Quiet.Contains(due),
	}
	if r, ok := v.results[m]; ok {
		entry.ResultID = r.id
		entry.ReceivedAt = r.receivedAt
		delete(v.results, m)
	}
	v.cov.Counts[state]++
	v.cov.Expected++
	return v.yield(entry)
}

// ceilMinute returns the first epoch minute at or after t. t must be after the epoch.
func ceilMinute(t time.Time) int64 {
	m := t.Unix() / 60
	if minuteTime(m).Before(t) {
		m++
	}
	return m
}

// alignUp returns the first slot minute at or after m.
func alignUp(m int64, s schedules.Slot) int64 {
	iv, off := int64(s.Interval), int64(s.Offset)
	return m + ((off-m%iv)%iv+iv)%iv
}

func minuteTime(m int64) time.Time { return time.Unix(m*60, 0).UTC() }
