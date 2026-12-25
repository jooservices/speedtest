//go:build integration

package alerts_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/ownerapi"
)

// JOOST-219 AC4: one window of exactly three slots across a pause and a resume with a new offset.
// 01:00 receives two scheduled failures (plus an unrelated manual upload), 02:00 is paused and
// 03:15 (resumed with offset 15) is missing. Every clock is injected; nothing reads wall time.
var (
	ac4Pause  = overdueBase.Add(90 * time.Minute)
	ac4Paused = overdueBase.Add(2 * time.Hour)
	ac4Resume = overdueBase.Add(150 * time.Minute)
	ac4Due    = overdueBase.Add(195 * time.Minute)
	ac4To     = ac4Due.Add(time.Minute)
	ac4Final  = ac4Due.Add(overdueGrace).Add(time.Minute)
)

const (
	ac4Engine = "ookla"
	ac4Event  = "test.overdue"
)

type ac4Seg struct {
	schedRev   int64
	revision   string
	offset     int
	scheduleOn bool
	from       time.Time
	to         *time.Time
}

// ac4Segments is the contiguous history: active 00:01-01:30, paused 01:30-02:30, resumed from 02:30.
func ac4Segments() []ac4Seg {
	pause, resume := ac4Pause, ac4Resume
	return []ac4Seg{
		{schedRev: 1, revision: overdueRevision, scheduleOn: true, from: overdueBase.Add(time.Minute), to: &pause},
		{schedRev: 2, revision: "1.2", from: ac4Pause, to: &resume},
		{schedRev: 3, revision: "1.3", offset: 15, scheduleOn: true, from: ac4Resume},
	}
}

// ac4Open inserts a current segment, confirmed one minute after it takes effect.
func ac4Open(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string, s ac4Seg) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO measurement_slot_segments(node_id,engine,schedule_revision,config_revision,
		interval_minutes,offset_minutes,schedule_enabled,node_enabled,quiet_start,quiet_end,timezone,effective_from,first_confirmed_at)
		VALUES ($1,$2,$3,$4,60,$5,$6,true,'','','UTC',$7,$8)`, node, ac4Engine, s.schedRev, s.revision, s.offset,
		s.scheduleOn, s.from, s.from.Add(time.Minute)); err != nil {
		t.Fatalf("open segment %s: %v", s.revision, err)
	}
}

// ac4Advance closes prev at its end, then opens next there. Closed rows are immutable and the
// overlap trigger rejects a second current segment, so the close must come first.
func ac4Advance(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string, prev, next ac4Seg) {
	t.Helper()
	tag, err := pool.Exec(ctx, `UPDATE measurement_slot_segments SET effective_to=$4
		WHERE node_id=$1 AND engine=$2 AND effective_from=$3 AND effective_to IS NULL`, node, ac4Engine, prev.from, *prev.to)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("close segment %s: rows=%d err=%v", prev.revision, tag.RowsAffected(), err)
	}
	ac4Open(t, ctx, pool, node, next)
}

// ac4Receipts stores two scheduled failures for 01:00 and one manual upload without a slot.
func ac4Receipts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) {
	t.Helper()
	slot := overdueDue
	overdueResult(t, ctx, pool, node, ac4Engine, &slot, overdueDue.Add(time.Minute), false)
	overdueResult(t, ctx, pool, node, ac4Engine, &slot, overdueDue.Add(2*time.Minute), false)
	overdueResult(t, ctx, pool, node, ac4Engine, nil, overdueDue.Add(3*time.Minute), true)
}

// ac4Quiet evaluates every tick (each one a restart) and requires no episode and no event yet.
func ac4Quiet(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string, ticks ...time.Time) {
	t.Helper()
	for _, at := range ticks {
		evaluateOverdue(t, ctx, pool, at)
		label := at.Format(time.RFC3339)
		overdueWant(t, "episodes at "+label, overdueCount(t, ctx, pool, overdueEpisodesSQL, node), 0)
		overdueWant(t, "events at "+label, overdueCount(t, ctx, pool, overdueEventsSQL, node, ac4Event), 0)
	}
}

const (
	ac4SegmentSQL = `SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid AND engine=$2
		AND schedule_revision=$3 AND config_revision=$4 AND interval_minutes=60 AND offset_minutes=$5
		AND schedule_enabled=$6 AND node_enabled AND effective_from=$7
		AND effective_to IS NOT DISTINCT FROM $8::timestamptz AND first_confirmed_at=$9`
	ac4SegmentsSQL = `SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid AND engine=$2`
	ac4OverlapSQL  = `SELECT count(*) FROM measurement_slot_segments a JOIN measurement_slot_segments b
		ON b.node_id=a.node_id AND b.engine=a.engine AND b.effective_from>a.effective_from
		WHERE a.node_id=$1::uuid AND a.engine=$2 AND (a.effective_to IS NULL OR a.effective_to>b.effective_from)`
	ac4OpenSQL = `SELECT count(*) FROM measurement_slot_episodes WHERE node_id=$1::uuid AND engine=$2
		AND due_minute=$3 AND revision=$4 AND closed_at IS NULL`
)

// ac4CheckHistory confirms revisions, exact effective times, confirmation and non-overlap.
func ac4CheckHistory(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string, segs []ac4Seg) {
	t.Helper()
	for _, s := range segs {
		got := overdueCount(t, ctx, pool, ac4SegmentSQL, node, ac4Engine, s.schedRev, s.revision, s.offset,
			s.scheduleOn, s.from, s.to, s.from.Add(time.Minute))
		overdueWant(t, "segment "+s.revision, got, 1)
	}
	overdueWant(t, "segments", overdueCount(t, ctx, pool, ac4SegmentsSQL, node, ac4Engine), len(segs))
	overdueWant(t, "overlapping segments", overdueCount(t, ctx, pool, ac4OverlapSQL, node, ac4Engine), 0)
}

// ac4CheckIncident requires exactly one open episode and event, on 03:15 only, across a restart.
func ac4CheckIncident(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) {
	t.Helper()
	for _, at := range []time.Time{ac4Final, ac4Final.Add(time.Minute)} {
		evaluateOverdue(t, ctx, pool, at)
		label := at.Format(time.RFC3339)
		overdueWant(t, "episodes at "+label, overdueCount(t, ctx, pool, overdueEpisodesSQL, node), 1)
		open := overdueCount(t, ctx, pool, ac4OpenSQL, node, ac4Engine, ac4Due.Unix()/60, "1.3")
		overdueWant(t, "open 03:15 episode at "+label, open, 1)
		overdueWant(t, "events at "+label, overdueCount(t, ctx, pool, overdueEventsSQL, node, ac4Event), 1)
	}
}

func ac4CheckRows(t *testing.T, rows []ownerapi.SlotRow) {
	t.Helper()
	want := []ownerapi.SlotRow{
		{Due: overdueDue, Revision: overdueRevision, Category: ownerapi.SlotCategories[1]},
		{Due: ac4Paused, Revision: "1.2", Category: ownerapi.SlotCategories[2]},
		{Due: ac4Due, Revision: "1.3", Category: ownerapi.SlotCategories[4]},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %+v, want %+v", rows, want)
	}
	for i := range want {
		if !rows[i].Due.Equal(want[i].Due) || rows[i].Revision != want[i].Revision || rows[i].Category != want[i].Category {
			t.Fatalf("row %d = %+v, want %+v", i, rows[i], want[i])
		}
	}
}

// ac4RowTotals recounts the categories from the rows in SlotCategories order.
func ac4RowTotals(t *testing.T, rows []ownerapi.SlotRow) (totals [6]int) {
	t.Helper()
	index := make(map[string]int, len(ownerapi.SlotCategories))
	for i, name := range ownerapi.SlotCategories {
		index[name] = i
	}
	for _, r := range rows {
		i, ok := index[r.Category]
		if !ok {
			t.Fatalf("unknown category %q", r.Category)
		}
		totals[i]++
	}
	return totals
}

func ac4Sum(totals [6]int) (n int) {
	for _, v := range totals {
		n += v
	}
	return n
}

// ac4CheckReport requires the AC4 denominator to equal the exact category counts and the engine.
func ac4CheckReport(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) {
	t.Helper()
	owner := &ownerapi.Store{DB: pool, Now: func() time.Time { return ac4Final }}
	rep, err := owner.SlotReconciliation(ctx, ownerapi.SlotQuery{Node: node, Engine: ac4Engine, From: overdueDue, To: ac4To})
	if err != nil {
		t.Fatalf("slot reconciliation: %v", err)
	}
	if rep.Node != node || rep.Engine != ac4Engine || !rep.HistoryComplete {
		t.Fatalf("report header = %q/%q complete=%v", rep.Node, rep.Engine, rep.HistoryComplete)
	}
	ac4CheckRows(t, rep.Rows)
	rowTotals := ac4RowTotals(t, rep.Rows)
	if want := [6]int{0, 1, 1, 0, 1, 0}; rep.Totals != want || rowTotals != want {
		t.Fatalf("totals = %v, rows give %v, want %v", rep.Totals, rowTotals, want)
	}
	overdueWant(t, "expected", rep.Expected, 3)
	overdueWant(t, "totals sum", ac4Sum(rep.Totals), rep.Expected)
	overdueWant(t, "rows", len(rep.Rows), rep.Expected)
	overdueWant(t, "grace minutes", rep.GraceMinutes, int(overdueGrace/time.Minute))
	overdueWant(t, "missing slots vs engine episodes", rep.Totals[4], overdueCount(t, ctx, pool, overdueEpisodesSQL, node))
}

func TestSlotOverdueWindowAC4Integration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	node := overdueNode(t, ctx, pool, "overdue-ac4-window")
	segs := ac4Segments()

	ac4Open(t, ctx, pool, node, segs[0])
	ac4Receipts(t, ctx, pool, node)
	ac4Quiet(t, ctx, pool, node, overdueDue.Add(overdueGrace))
	ac4Advance(t, ctx, pool, node, segs[0], segs[1])
	ac4Quiet(t, ctx, pool, node, ac4Paused.Add(overdueGrace))
	ac4Advance(t, ctx, pool, node, segs[1], segs[2])
	ac4Quiet(t, ctx, pool, node, ac4Due, ac4Due.Add(overdueGrace/2))
	ac4CheckHistory(t, ctx, pool, node, segs)

	ac4CheckIncident(t, ctx, pool, node)
	ac4CheckReport(t, ctx, pool, node)
}
