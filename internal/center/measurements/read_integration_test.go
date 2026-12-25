//go:build integration

package measurements

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/schedules"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/testenv"
)

// measurementsTestPool is the guarded test database helper of package db, copied for this package.
func measurementsTestPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	path, err := filepath.Abs("../../../.env")
	if err != nil {
		t.Fatal(err)
	}
	values, err := godotenv.Read(path)
	if err != nil {
		t.Fatal("a configured worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid test configuration")
	}
	// Fail closed before connecting, then verify the server-side identity/marker.
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Log("PASS: non-live database name and ownership marker verified")
	// The guarded database is empty and shared with other non-parallel test packages:
	// reset it, migrate it before any transaction, and reset it again afterwards.
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}

// itT0 is a UTC midnight, so every interval dividing a day aligns to it in epoch minutes.
var itT0 = time.Date(2025, time.March, 3, 0, 0, 0, 0, time.UTC)

// itIP is a documentation address (TEST-NET-1) used by every result fixture.
const itIP = "192.0.2.10"

const itGrace = 30 * time.Minute

var errItUnexpectedQuery = errors.New("measurements test: unexpected query")

var itAllStates = []schedules.SlotState{
	schedules.ReceivedSuccess,
	schedules.ReceivedFailure,
	schedules.ExplainedExclusion,
	schedules.PendingGrace,
	schedules.Missing,
	schedules.InsufficientHistory,
}

func itAt(h, m int) time.Time {
	return itT0.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
}

func itMinute(t time.Time) int64 { return t.Unix() / 60 }

func itPtr(t time.Time) *time.Time { return &t }

// itBegin opens the guarded pool and a transaction that is always rolled back.
func itBegin(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	pool, ctx := measurementsTestPool(t)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() {
		if err := tx.Rollback(context.Background()); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("rollback: %v", err)
		}
	})
	itExec(t, ctx, tx, `INSERT INTO ip_addresses (ip) VALUES ($1::inet) ON CONFLICT (ip) DO NOTHING`, itIP)
	return ctx, tx
}

func itExec(t *testing.T, ctx context.Context, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("fixture failed: %v", err)
	}
}

// itNode inserts a node. Its trigger only updates existing schedules, so no segment appears.
func itNode(t *testing.T, ctx context.Context, tx pgx.Tx) string {
	t.Helper()
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO nodes (id, name, expected_down_mbps, expected_up_mbps)
VALUES (gen_random_uuid(), 'walk-it-' || gen_random_uuid()::text, 100, 20)
RETURNING id::text`).Scan(&id); err != nil {
		t.Fatalf("insert node: %v", err)
	}
	return id
}

type itSeg struct {
	engine      string
	schedRev    int64
	rev         string
	interval    int
	offset      int
	scheduleOff bool
	nodeOff     bool
	quietStart  string
	quietEnd    string
	from        time.Time
	to          *time.Time
	confirmed   *time.Time
}

// itSegment seeds one historical segment directly, without a live schedule.
func itSegment(t *testing.T, ctx context.Context, tx pgx.Tx, node string, s itSeg) {
	t.Helper()
	if s.engine == "" {
		s.engine = "ookla"
	}
	itExec(t, ctx, tx, `INSERT INTO measurement_slot_segments
(node_id, engine, schedule_revision, config_revision, interval_minutes, offset_minutes,
 schedule_enabled, node_enabled, quiet_start, quiet_end, timezone,
 effective_from, effective_to, first_confirmed_at)
VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'UTC', $11, $12, $13)`,
		node, s.engine, s.schedRev, s.rev, s.interval, s.offset, !s.scheduleOff, !s.nodeOff,
		s.quietStart, s.quietEnd, s.from, s.to, s.confirmed)
}

func itSkip(t *testing.T, ctx context.Context, tx pgx.Tx, node, engine, rev string, from, through int64, received time.Time) {
	t.Helper()
	itExec(t, ctx, tx, `INSERT INTO measurement_slot_skips
(node_id, engine, revision, from_minute, through_minute, received_at)
VALUES ($1::uuid, $2, $3, $4, $5, $6)`, node, engine, rev, from, through, received)
}

type itRes struct {
	engine   string
	rev      string
	slot     time.Time
	status   string
	received time.Time
	manual   bool
}

// itResult inserts one result and returns its id. Manual results carry no slot.
func itResult(t *testing.T, ctx context.Context, tx pgx.Tx, node string, r itRes) string {
	t.Helper()
	if r.engine == "" {
		r.engine = "ookla"
	}
	var down, up, ping, server, serverObj, errText, rev, minute any
	if r.status == "failed" {
		errText = "fixture failure"
	} else {
		down, up, ping, server = 100.0, 20.0, 10.0, 1
		serverObj = `{"name":"Fixture server"}`
	}
	if !r.manual {
		rev, minute = r.rev, itMinute(r.slot)
	}
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO results
(id, node_id, engine, ts, status, down_mbps, up_mbps, ping_ms, server_id, ip, threads,
 error, manual, slot_revision, slot_minute, received_at, server)
VALUES (gen_random_uuid(), $1::uuid, $2, $3, $4, $5, $6, $7, $8, $9::inet, 4, $10, $11, $12, $13, $14, $15::jsonb)
RETURNING id::text`,
		node, r.engine, r.slot, r.status, down, up, ping, server, itIP, errText, r.manual, rev, minute, r.received, serverObj).Scan(&id)
	if err != nil {
		t.Fatalf("insert result: %v", err)
	}
	return id
}

func itWalk(t *testing.T, ctx context.Context, tx pgx.Tx, node, engine string, from, to, now time.Time, grace time.Duration) ([]Entry, Coverage) {
	t.Helper()
	var got []Entry
	cov, err := Walk(ctx, tx, node, engine, from, to, now, grace, func(e Entry) error {
		got = append(got, e)
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if cov.Expected != len(got) {
		t.Fatalf("Expected = %d, yielded %d", cov.Expected, len(got))
	}
	return got, cov
}

func itEntry(due time.Time, state schedules.SlotState, rev string, active bool) Entry {
	return Entry{Due: due, State: state, Revision: rev, Active: active}
}

func itHit(e Entry, id string, received time.Time) Entry {
	e.ResultID, e.ReceivedAt = id, received
	return e
}

func itCheck(t *testing.T, got, want []Entry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d entries %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if !g.Due.Equal(w.Due) || g.Due.Location() != time.UTC || g.State != w.State || g.Revision != w.Revision ||
			g.ResultID != w.ResultID || !g.ReceivedAt.Equal(w.ReceivedAt) || g.Active != w.Active {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
	}
}

func itCoverage(t *testing.T, cov Coverage, complete bool, want map[schedules.SlotState]int) {
	t.Helper()
	if cov.HistoryComplete != complete {
		t.Errorf("HistoryComplete = %v, want %v", cov.HistoryComplete, complete)
	}
	if len(cov.Counts) != len(itAllStates) {
		t.Errorf("Counts has %d states, want %d: %v", len(cov.Counts), len(itAllStates), cov.Counts)
	}
	for s := range want {
		if _, ok := cov.Counts[s]; !ok {
			t.Errorf("want names unknown state %q", s)
		}
	}
	sum := 0
	for _, s := range itAllStates {
		n, ok := cov.Counts[s]
		if !ok {
			t.Errorf("Counts lacks %q", s)
		}
		if n != want[s] {
			t.Errorf("Counts[%q] = %d, want %d", s, n, want[s])
		}
		sum += n
	}
	if cov.Expected != sum {
		t.Errorf("Expected = %d, counts sum to %d", cov.Expected, sum)
	}
}

func TestWalkIntegrationScheduleEdits(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), to: itPtr(itAt(3, 0)), confirmed: itPtr(itAt(0, 0))})
	itSegment(t, ctx, tx, node, itSeg{schedRev: 2, rev: "2.0", interval: 30, offset: 15, from: itAt(3, 0), confirmed: itPtr(itAt(3, 0))})
	okA := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(0, 0), status: "ok", received: itAt(0, 2)})
	failA := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(1, 0), status: "failed", received: itAt(1, 3)})
	degB := itResult(t, ctx, tx, node, itRes{rev: "2.0", slot: itAt(3, 15), status: "degraded", received: itAt(3, 20)})
	// The new revision before its segment and the old revision after its segment match nothing.
	itResult(t, ctx, tx, node, itRes{rev: "2.0", slot: itAt(2, 0), status: "ok", received: itAt(2, 1)})
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(4, 0), status: "ok", received: itAt(4, 1)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(5, 0), itAt(5, 0), itGrace)
	itCheck(t, got, []Entry{
		itHit(itEntry(itAt(0, 0), schedules.ReceivedSuccess, "1.0", false), okA, itAt(0, 2)),
		itHit(itEntry(itAt(1, 0), schedules.ReceivedFailure, "1.0", false), failA, itAt(1, 3)),
		itEntry(itAt(2, 0), schedules.Missing, "1.0", false),
		itHit(itEntry(itAt(3, 15), schedules.ReceivedSuccess, "2.0", true), degB, itAt(3, 20)),
		itEntry(itAt(3, 45), schedules.Missing, "2.0", true),
		itEntry(itAt(4, 15), schedules.Missing, "2.0", true),
		itEntry(itAt(4, 45), schedules.PendingGrace, "2.0", true),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.ReceivedSuccess: 2,
		schedules.ReceivedFailure: 1,
		schedules.Missing:         3,
		schedules.PendingGrace:    1,
	})
}

func TestWalkIntegrationPartialHistory(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(1, 0), to: itPtr(itAt(2, 0)), confirmed: itPtr(itAt(1, 0))})
	itSegment(t, ctx, tx, node, itSeg{schedRev: 2, rev: "1.1", interval: 60, from: itAt(3, 0), to: itPtr(itAt(4, 0)), confirmed: itPtr(itAt(3, 0))})
	// A result inside the gap matches no recorded segment and is not reported.
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(2, 0), status: "ok", received: itAt(2, 1)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(5, 0), itAt(6, 0), itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(1, 0), schedules.Missing, "1.0", false),
		itEntry(itAt(3, 0), schedules.Missing, "1.1", false),
	})
	itCoverage(t, cov, false, map[schedules.SlotState]int{schedules.Missing: 2})

	got, cov = itWalk(t, ctx, tx, node, "ookla", itAt(2, 0), itAt(3, 0), itAt(6, 0), itGrace)
	itCheck(t, got, nil)
	itCoverage(t, cov, false, nil)

	got, cov = itWalk(t, ctx, tx, node, "ookla", itAt(1, 0), itAt(2, 0), itAt(6, 0), itGrace)
	itCheck(t, got, []Entry{itEntry(itAt(1, 0), schedules.Missing, "1.0", false)})
	itCoverage(t, cov, true, map[schedules.SlotState]int{schedules.Missing: 1})
}

func TestWalkIntegrationUnconfirmed(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), to: itPtr(itAt(2, 0))})
	itSegment(t, ctx, tx, node, itSeg{schedRev: 2, rev: "1.1", interval: 60, from: itAt(2, 0), confirmed: itPtr(itAt(4, 0))})
	ok := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(1, 0), status: "ok", received: itAt(1, 5)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(6, 0), itAt(6, 0), itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(0, 0), schedules.InsufficientHistory, "1.0", false),
		itHit(itEntry(itAt(1, 0), schedules.ReceivedSuccess, "1.0", false), ok, itAt(1, 5)),
		itEntry(itAt(2, 0), schedules.InsufficientHistory, "1.1", false),
		itEntry(itAt(3, 0), schedules.InsufficientHistory, "1.1", false),
		itEntry(itAt(4, 0), schedules.Missing, "1.1", true),
		itEntry(itAt(5, 0), schedules.Missing, "1.1", true),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.InsufficientHistory: 3,
		schedules.ReceivedSuccess:     1,
		schedules.Missing:             2,
	})
}

func TestWalkIntegrationPauseAndQuiet(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, scheduleOff: true, from: itAt(0, 0), to: itPtr(itAt(2, 0)), confirmed: itPtr(itAt(0, 0))})
	itSegment(t, ctx, tx, node, itSeg{schedRev: 2, rev: "1.1", interval: 60, nodeOff: true, from: itAt(2, 0), to: itPtr(itAt(4, 0)), confirmed: itPtr(itAt(2, 0))})
	itSegment(t, ctx, tx, node, itSeg{schedRev: 3, rev: "1.2", interval: 60, quietStart: "05:30", quietEnd: "06:30", from: itAt(4, 0), confirmed: itPtr(itAt(4, 0))})
	ok := itResult(t, ctx, tx, node, itRes{rev: "1.1", slot: itAt(3, 0), status: "ok", received: itAt(3, 1)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(8, 0), itAt(10, 0), itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(0, 0), schedules.ExplainedExclusion, "1.0", false),
		itEntry(itAt(1, 0), schedules.ExplainedExclusion, "1.0", false),
		itEntry(itAt(2, 0), schedules.ExplainedExclusion, "1.1", false),
		itHit(itEntry(itAt(3, 0), schedules.ReceivedSuccess, "1.1", false), ok, itAt(3, 1)),
		itEntry(itAt(4, 0), schedules.Missing, "1.2", true),
		itEntry(itAt(5, 0), schedules.Missing, "1.2", true),
		itEntry(itAt(6, 0), schedules.ExplainedExclusion, "1.2", false),
		itEntry(itAt(7, 0), schedules.Missing, "1.2", true),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.ExplainedExclusion: 4,
		schedules.ReceivedSuccess:    1,
		schedules.Missing:            3,
	})
}

func TestWalkIntegrationOverlappingSkips(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 30, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	known := itAt(-1, 0)
	lo := itMinute(itAt(0, 0))
	// Ends one minute before the window.
	itSkip(t, ctx, tx, node, "ookla", "1.0", lo-100, lo-1, known)
	// Overlapping and adjacent ranges merge into 00:30 through 01:30.
	itSkip(t, ctx, tx, node, "ookla", "1.0", itMinute(itAt(0, 30)), itMinute(itAt(1, 0)), known)
	itSkip(t, ctx, tx, node, "ookla", "1.0", itMinute(itAt(0, 50)), itMinute(itAt(1, 10)), known)
	itSkip(t, ctx, tx, node, "ookla", "1.0", itMinute(itAt(1, 11)), itMinute(itAt(1, 30)), known)
	// Covers no slot.
	itSkip(t, ctx, tx, node, "ookla", "1.0", itMinute(itAt(2, 10)), itMinute(itAt(2, 20)), known)
	// Another revision, another engine, and a skip not yet known by now.
	itSkip(t, ctx, tx, node, "ookla", "9.9", itMinute(itAt(2, 0)), itMinute(itAt(2, 0)), known)
	itSkip(t, ctx, tx, node, "librespeed", "1.0", itMinute(itAt(2, 0)), itMinute(itAt(2, 0)), known)
	itSkip(t, ctx, tx, node, "ookla", "1.0", itMinute(itAt(2, 30)), itMinute(itAt(2, 30)), itAt(3, 1))
	ok := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(1, 0), status: "ok", received: itAt(1, 2)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(3, 0), itAt(3, 0), itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(0, 0), schedules.Missing, "1.0", true),
		itEntry(itAt(0, 30), schedules.ExplainedExclusion, "1.0", false),
		itHit(itEntry(itAt(1, 0), schedules.ReceivedSuccess, "1.0", false), ok, itAt(1, 2)),
		itEntry(itAt(1, 30), schedules.ExplainedExclusion, "1.0", false),
		itEntry(itAt(2, 0), schedules.Missing, "1.0", true),
		itEntry(itAt(2, 30), schedules.Missing, "1.0", true),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.Missing:            3,
		schedules.ExplainedExclusion: 2,
		schedules.ReceivedSuccess:    1,
	})
}

func TestWalkIntegrationGraceBoundary(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	cases := []struct {
		name  string
		now   time.Time
		state schedules.SlotState
	}{
		{"window end", itAt(2, 1), schedules.PendingGrace},
		{"one second before deadline", itAt(2, 30).Add(-time.Second), schedules.PendingGrace},
		{"deadline", itAt(2, 30), schedules.Missing},
		{"after deadline", itAt(2, 31), schedules.Missing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(2, 0), itAt(2, 1), c.now, itGrace)
			itCheck(t, got, []Entry{itEntry(itAt(2, 0), c.state, "1.0", true)})
			itCoverage(t, cov, true, map[schedules.SlotState]int{c.state: 1})
		})
	}
}

func TestWalkIntegrationFreshFailureAndEarliestDuplicate(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	// Received before its slot: ineligible.
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(0, 0), status: "ok", received: itAt(0, -1)})
	earliest := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(0, 0), status: "failed", received: itAt(0, 5)})
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(0, 0), status: "ok", received: itAt(0, 10)})
	// Received after now: ineligible.
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(1, 0), status: "ok", received: itAt(3, 1)})
	// A failure still inside the grace period is a received result.
	fresh := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(2, 0), status: "failed", received: itAt(2, 1)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(3, 0), itAt(3, 0), 90*time.Minute)
	itCheck(t, got, []Entry{
		itHit(itEntry(itAt(0, 0), schedules.ReceivedFailure, "1.0", true), earliest, itAt(0, 5)),
		itEntry(itAt(1, 0), schedules.Missing, "1.0", true),
		itHit(itEntry(itAt(2, 0), schedules.ReceivedFailure, "1.0", true), fresh, itAt(2, 1)),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.ReceivedFailure: 2,
		schedules.Missing:         1,
	})
}

func TestWalkIntegrationManualAndWrongRevision(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	itResult(t, ctx, tx, node, itRes{slot: itAt(0, 0), status: "ok", received: itAt(0, 1), manual: true})
	itResult(t, ctx, tx, node, itRes{rev: "1.1", slot: itAt(1, 0), status: "ok", received: itAt(1, 1)})
	// Off the slot grid of its revision.
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(2, 5), status: "ok", received: itAt(2, 6)})
	// An earlier manual result never wins over the scheduled one.
	itResult(t, ctx, tx, node, itRes{slot: itAt(3, 0), status: "ok", received: itAt(3, 0), manual: true})
	ok := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(3, 0), status: "ok", received: itAt(3, 4)})

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(0, 0), itAt(4, 0), itAt(4, 0), itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(0, 0), schedules.Missing, "1.0", true),
		itEntry(itAt(1, 0), schedules.Missing, "1.0", true),
		itEntry(itAt(2, 0), schedules.Missing, "1.0", true),
		itHit(itEntry(itAt(3, 0), schedules.ReceivedSuccess, "1.0", true), ok, itAt(3, 4)),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.Missing:         3,
		schedules.ReceivedSuccess: 1,
	})
}

func TestWalkIntegrationEndExclusive(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(0, 0), status: "ok", received: itAt(0, 1)})
	mid := itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(2, 0), status: "ok", received: itAt(2, 1)})
	itResult(t, ctx, tx, node, itRes{rev: "1.0", slot: itAt(3, 0), status: "ok", received: itAt(3, 1)})
	now := itAt(5, 0)

	got, cov := itWalk(t, ctx, tx, node, "ookla", itAt(1, 0).Add(-30*time.Second), itAt(3, 0), now, itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(1, 0), schedules.Missing, "1.0", true),
		itHit(itEntry(itAt(2, 0), schedules.ReceivedSuccess, "1.0", true), mid, itAt(2, 1)),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.Missing:         1,
		schedules.ReceivedSuccess: 1,
	})

	got, cov = itWalk(t, ctx, tx, node, "ookla", itAt(1, 0), itAt(2, 0), now, itGrace)
	itCheck(t, got, []Entry{itEntry(itAt(1, 0), schedules.Missing, "1.0", true)})
	itCoverage(t, cov, true, map[schedules.SlotState]int{schedules.Missing: 1})

	got, cov = itWalk(t, ctx, tx, node, "ookla", itAt(1, 0), itAt(2, 0).Add(30*time.Second), now, itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(1, 0), schedules.Missing, "1.0", true),
		itHit(itEntry(itAt(2, 0), schedules.ReceivedSuccess, "1.0", true), mid, itAt(2, 1)),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.Missing:         1,
		schedules.ReceivedSuccess: 1,
	})
}

func TestWalkIntegrationIsolatesNodesAndEngines(t *testing.T) {
	ctx, tx := itBegin(t)
	a := itNode(t, ctx, tx)
	b := itNode(t, ctx, tx)
	for _, n := range []string{a, b} {
		itSegment(t, ctx, tx, n, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	}
	itSegment(t, ctx, tx, a, itSeg{engine: "librespeed", schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	known := itAt(-1, 0)
	m1 := itMinute(itAt(1, 0))
	itSkip(t, ctx, tx, a, "librespeed", "1.0", m1, m1, known)
	itSkip(t, ctx, tx, b, "ookla", "1.0", m1, m1, known)
	aOokla := itResult(t, ctx, tx, a, itRes{rev: "1.0", slot: itAt(2, 0), status: "ok", received: itAt(2, 1)})
	aLibre := itResult(t, ctx, tx, a, itRes{engine: "librespeed", rev: "1.0", slot: itAt(0, 0), status: "failed", received: itAt(0, 2)})
	bOokla := itResult(t, ctx, tx, b, itRes{rev: "1.0", slot: itAt(0, 0), status: "ok", received: itAt(0, 3)})

	got, cov := itWalk(t, ctx, tx, a, "ookla", itAt(0, 0), itAt(3, 0), itAt(3, 0), itGrace)
	itCheck(t, got, []Entry{
		itEntry(itAt(0, 0), schedules.Missing, "1.0", true),
		itEntry(itAt(1, 0), schedules.Missing, "1.0", true),
		itHit(itEntry(itAt(2, 0), schedules.ReceivedSuccess, "1.0", true), aOokla, itAt(2, 1)),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.Missing:         2,
		schedules.ReceivedSuccess: 1,
	})

	got, cov = itWalk(t, ctx, tx, a, "librespeed", itAt(0, 0), itAt(3, 0), itAt(3, 0), itGrace)
	itCheck(t, got, []Entry{
		itHit(itEntry(itAt(0, 0), schedules.ReceivedFailure, "1.0", true), aLibre, itAt(0, 2)),
		itEntry(itAt(1, 0), schedules.ExplainedExclusion, "1.0", false),
		itEntry(itAt(2, 0), schedules.Missing, "1.0", true),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.ReceivedFailure:    1,
		schedules.ExplainedExclusion: 1,
		schedules.Missing:            1,
	})

	got, cov = itWalk(t, ctx, tx, b, "ookla", itAt(0, 0), itAt(3, 0), itAt(3, 0), itGrace)
	itCheck(t, got, []Entry{
		itHit(itEntry(itAt(0, 0), schedules.ReceivedSuccess, "1.0", true), bOokla, itAt(0, 3)),
		itEntry(itAt(1, 0), schedules.ExplainedExclusion, "1.0", false),
		itEntry(itAt(2, 0), schedules.Missing, "1.0", true),
	})
	itCoverage(t, cov, true, map[schedules.SlotState]int{
		schedules.ReceivedSuccess:    1,
		schedules.ExplainedExclusion: 1,
		schedules.Missing:            1,
	})
}

func TestWalkIntegrationStopsOnYieldError(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	itSegment(t, ctx, tx, node, itSeg{schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	stop := errors.New("stop")
	calls := 0
	cov, err := Walk(ctx, tx, node, "ookla", itAt(0, 0), itAt(3, 0), itAt(3, 0), itGrace, func(Entry) error {
		calls++
		if calls == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("Walk = %v, want the yield error", err)
	}
	if calls != 2 {
		t.Fatalf("yield called %d times, want 2", calls)
	}
	if cov.Expected != 0 || cov.Counts != nil || cov.HistoryComplete {
		t.Fatalf("coverage = %+v, want zero on error", cov)
	}
}

func TestWalkIntegrationMaxWindowWithoutHistory(t *testing.T) {
	ctx, tx := itBegin(t)
	node := itNode(t, ctx, tx)
	// History for another engine only.
	itSegment(t, ctx, tx, node, itSeg{engine: "librespeed", schedRev: 1, rev: "1.0", interval: 60, from: itAt(0, 0), confirmed: itPtr(itAt(0, 0))})
	from := itAt(0, 0)
	to := from.Add(MaxWindow)
	calls := 0
	cov, err := Walk(ctx, tx, node, "ookla", from, to, to, itGrace, func(Entry) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if calls != 0 {
		t.Fatalf("yield called %d times, want 0", calls)
	}
	itCoverage(t, cov, false, nil)
}

// itNoDBTx satisfies pgx.Tx and fails any query, proving validation runs before the database.
type itNoDBTx struct{ pgx.Tx }

func (itNoDBTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errItUnexpectedQuery
}

func TestWalkIntegrationRejectsBadArguments(t *testing.T) {
	type args struct {
		tx      pgx.Tx
		node    string
		engine  string
		from    time.Time
		to      time.Time
		now     time.Time
		grace   time.Duration
		noYield bool
	}
	valid := func() args {
		return args{tx: itNoDBTx{}, node: "00000000-0000-4000-8000-000000000001", engine: "ookla",
			from: itAt(0, 0), to: itAt(1, 0), now: itAt(1, 0), grace: itGrace}
	}
	lastEnd := minuteTime(maxMinute + 1)
	cases := []struct {
		name   string
		edit   func(*args)
		passes bool
	}{
		{"valid", func(*args) {}, true},
		{"librespeed", func(a *args) { a.engine = "librespeed" }, true},
		{"exact max window", func(a *args) { a.to = a.from.Add(MaxWindow); a.now = a.to }, true},
		{"first slot minute", func(a *args) { a.from = time.Unix(60, 0); a.to = a.from.Add(time.Hour); a.now = a.to }, true},
		{"last slot minute", func(a *args) { a.from = lastEnd.Add(-time.Hour); a.to = lastEnd; a.now = lastEnd }, true},
		{"non-UTC inputs", func(a *args) {
			z := time.FixedZone("UTC+7", 7*3600)
			a.from, a.to, a.now = a.from.In(z), a.to.In(z), a.now.In(z)
		}, true},
		{"nil transaction", func(a *args) { a.tx = nil }, false},
		{"nil yield", func(a *args) { a.noYield = true }, false},
		{"empty node", func(a *args) { a.node = "" }, false},
		{"unknown engine", func(a *args) { a.engine = "speedtest" }, false},
		{"empty engine", func(a *args) { a.engine = "" }, false},
		{"uppercase engine", func(a *args) { a.engine = "Ookla" }, false},
		{"empty window", func(a *args) { a.to = a.from }, false},
		{"inverted window", func(a *args) { a.from = a.to.Add(time.Minute) }, false},
		{"window over max", func(a *args) { a.to = a.from.Add(MaxWindow + time.Second); a.now = a.to }, false},
		{"now before end", func(a *args) { a.now = a.to.Add(-time.Second) }, false},
		{"zero grace", func(a *args) { a.grace = 0 }, false},
		{"negative grace", func(a *args) { a.grace = -time.Minute }, false},
		{"before first slot minute", func(a *args) { a.from = time.Unix(59, 0); a.to = time.Unix(3600, 0); a.now = a.to }, false},
		{"after last slot minute", func(a *args) { a.from = lastEnd; a.to = lastEnd.Add(time.Minute); a.now = a.to }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := valid()
			c.edit(&a)
			calls := 0
			var yield func(Entry) error
			if !a.noYield {
				yield = func(Entry) error {
					calls++
					return nil
				}
			}
			cov, err := Walk(context.Background(), a.tx, a.node, a.engine, a.from, a.to, a.now, a.grace, yield)
			if c.passes {
				if !errors.Is(err, errItUnexpectedQuery) {
					t.Fatalf("Walk = %v, want validation to pass and reach the database", err)
				}
			} else if err == nil || errors.Is(err, errItUnexpectedQuery) {
				t.Fatalf("Walk = %v, want a validation error", err)
			}
			if calls != 0 || cov.Expected != 0 || cov.Counts != nil || cov.HistoryComplete {
				t.Fatalf("calls = %d, coverage = %+v, want none", calls, cov)
			}
		})
	}
}
