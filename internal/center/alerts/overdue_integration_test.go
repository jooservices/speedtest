//go:build integration

package alerts_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/catalog"
)

// JOOST-219: slot overdue lifecycle over historical segments, UTC baseline, injected clock.
// Segments start one minute after the baseline so the first due slot is overdueDue (01:00Z).
var (
	overdueBase  = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	overdueDue   = overdueBase.Add(time.Hour)
	overdueGrace = time.Duration(catalog.OverdueGraceDefault * float64(time.Minute))
)

const overdueRevision = "1.1"

type overdueSegment struct {
	engine, quietStart, quietEnd string
	scheduleOn, nodeOn           bool
	confirmed                    *time.Time
}

func overdueEligible(engine string) overdueSegment {
	confirmed := overdueBase.Add(2 * time.Minute)
	return overdueSegment{engine: engine, scheduleOn: true, nodeOn: true, confirmed: &confirmed}
}

func overdueNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string, segs ...overdueSegment) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,last_seen_at)
		VALUES (gen_random_uuid(),$1,100,50,$2) RETURNING id::text`, name, overdueDue.Add(overdueGrace)).Scan(&id); err != nil {
		t.Fatalf("create overdue node: %v", err)
	}
	for _, s := range segs {
		if _, err := pool.Exec(ctx, `INSERT INTO measurement_slot_segments(node_id,engine,schedule_revision,config_revision,
			interval_minutes,offset_minutes,schedule_enabled,node_enabled,quiet_start,quiet_end,timezone,effective_from,first_confirmed_at)
			VALUES ($1,$2,1,$3,60,0,$4,$5,$6,$7,'UTC',$8,$9)`, id, s.engine, overdueRevision, s.scheduleOn, s.nodeOn,
			s.quietStart, s.quietEnd, overdueBase.Add(time.Minute), s.confirmed); err != nil {
			t.Fatalf("create overdue segment: %v", err)
		}
	}
	return id
}

// overdueResult stores a failed result (nonempty error, NULL ip): failures count as received.
func overdueResult(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node, engine string, slot *time.Time, received time.Time, manual bool) string {
	t.Helper()
	var minute, revision any
	if slot != nil {
		minute, revision = slot.Unix()/60, overdueRevision
	}
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO results(id,node_id,engine,ts,status,error,ip,threads,manual,slot_revision,slot_minute,received_at)
		VALUES (gen_random_uuid(),$1,$2,$3,'failed','engine timeout',NULL,4,$4,$5,$6,$3) RETURNING id::text`,
		node, engine, received, manual, revision, minute).Scan(&id); err != nil {
		t.Fatalf("create overdue result: %v", err)
	}
	return id
}

func enableOverdueEvent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels)
		VALUES ('test.overdue',true,'warn',ARRAY['telegram'])`); err != nil {
		t.Fatalf("enable test.overdue: %v", err)
	}
}

func overdueStore(t *testing.T, pool *pgxpool.Pool, at time.Time) *alerts.Store {
	t.Helper()
	store, _ := integrationAlertStores(t, pool, []string{"telegram"}, nil)
	store.Now = func() time.Time { return at }
	return store
}

// evaluateOverdue builds a fresh store each call, so every call is also a restart.
func evaluateOverdue(t *testing.T, ctx context.Context, pool *pgxpool.Pool, at time.Time) {
	t.Helper()
	if err := overdueStore(t, pool, at).EvaluateSlotOverdue(ctx); err != nil {
		t.Fatalf("evaluate overdue at %s: %v", at.Format(time.RFC3339), err)
	}
}

func overdueCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("overdue count: %v", err)
	}
	return n
}

func overdueWant(t *testing.T, label string, got, want int) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %d, want %d", label, got, want)
	}
}

const (
	overdueEpisodesSQL = `SELECT count(*) FROM measurement_slot_episodes WHERE ($1::uuid IS NULL OR node_id=$1::uuid)`
	overdueEventsSQL   = `SELECT count(*) FROM alert_events WHERE ($1::uuid IS NULL OR node_id=$1::uuid) AND event_key=$2`
	overdueOutboxSQL   = `SELECT count(*) FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id
		WHERE ($1::uuid IS NULL OR e.node_id=$1::uuid) AND e.event_key=$2`
	overdueTelegramSQL = overdueOutboxSQL + ` AND o.channels=ARRAY['telegram']::text[]`
)

func TestSlotOverdueOpensOnceAtGraceAC1Integration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	a := overdueNode(t, ctx, pool, "overdue-a", overdueEligible("ookla"), overdueEligible("librespeed"))
	b := overdueNode(t, ctx, pool, "overdue-b", overdueEligible("ookla"))
	due := overdueDue
	overdueResult(t, ctx, pool, a, "librespeed", &due, due.Add(time.Minute), false)
	overdueResult(t, ctx, pool, b, "ookla", &due, due.Add(time.Minute), false)

	evaluateOverdue(t, ctx, pool, due.Add(overdueGrace-time.Second))
	overdueWant(t, "episodes just before grace", overdueCount(t, ctx, pool, overdueEpisodesSQL, nil), 0)

	at := due.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	evaluateOverdue(t, ctx, pool, at.Add(time.Minute)) // restart
	stores := make([]*alerts.Store, 8)
	for i := range stores {
		stores[i] = overdueStore(t, pool, at.Add(2*time.Minute))
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(stores))
	for _, s := range stores {
		wg.Add(1)
		go func(s *alerts.Store) {
			defer wg.Done()
			errs <- s.EvaluateSlotOverdue(ctx)
		}(s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent evaluate: %v", err)
		}
	}

	overdueWant(t, "all episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, nil), 1)
	var engine, kind string
	var minute int64
	var telegramOnly bool
	if err := pool.QueryRow(ctx, `SELECT engine,kind,due_minute,notified_channels=ARRAY['telegram']::text[]
		FROM measurement_slot_episodes WHERE node_id=$1 AND closed_at IS NULL`, a).Scan(&engine, &kind, &minute, &telegramOnly); err != nil {
		t.Fatalf("load node A episode: %v", err)
	}
	if engine != "ookla" || kind != "never_measured" || minute != due.Unix()/60 || !telegramOnly {
		t.Fatalf("episode = %s/%s/%d telegram=%v", engine, kind, minute, telegramOnly)
	}
	overdueWant(t, "node A overdue events", overdueCount(t, ctx, pool, overdueEventsSQL, a, "test.overdue"), 1)
	overdueWant(t, "node B overdue events", overdueCount(t, ctx, pool, overdueEventsSQL, b, "test.overdue"), 0)
	overdueWant(t, "overdue outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, nil, "test.overdue"), 1)
	overdueWant(t, "overdue telegram outbox", overdueCount(t, ctx, pool, overdueTelegramSQL, a, "test.overdue"), 1)
}

func TestSlotOverdueExcludedSlotsAC2Integration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	paused, disabled, quiet := overdueEligible("ookla"), overdueEligible("ookla"), overdueEligible("ookla")
	paused.scheduleOn, disabled.nodeOn = false, false
	quiet.quietStart, quiet.quietEnd = "00:30", "01:30"
	deferredAt := overdueDue.Add(time.Minute)
	deferred, unconfirmed := overdueEligible("ookla"), overdueEligible("ookla")
	deferred.confirmed, unconfirmed.confirmed = &deferredAt, nil
	segs := map[string]overdueSegment{"paused": paused, "disabled": disabled, "quiet": quiet,
		"deferred": deferred, "unconfirmed": unconfirmed, "skipped": overdueEligible("ookla")}
	nodes := make(map[string]string, len(segs))
	for name, seg := range segs {
		nodes[name] = overdueNode(t, ctx, pool, "overdue-"+name, seg)
	}
	if _, err := pool.Exec(ctx, `UPDATE nodes SET enabled=false WHERE id=$1`, nodes["disabled"]); err != nil {
		t.Fatalf("disable node: %v", err)
	}
	minute := overdueDue.Unix() / 60
	if _, err := pool.Exec(ctx, `INSERT INTO measurement_slot_skips(node_id,engine,revision,from_minute,through_minute)
		VALUES ($1,'ookla',$2,$3,$3)`, nodes["skipped"], overdueRevision, minute); err != nil {
		t.Fatalf("create skip: %v", err)
	}

	at := overdueDue.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	evaluateOverdue(t, ctx, pool, at.Add(time.Minute)) // restart
	old := overdueBase
	for _, node := range nodes {
		overdueResult(t, ctx, pool, node, "ookla", &old, at.Add(2*time.Minute), false)
	}
	evaluateOverdue(t, ctx, pool, at.Add(3*time.Minute))

	overdueWant(t, "episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, nil), 0)
	for _, key := range []string{"test.overdue", "test.on_schedule"} {
		overdueWant(t, key+" events", overdueCount(t, ctx, pool, overdueEventsSQL, nil, key), 0)
		overdueWant(t, key+" outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, nil, key), 0)
	}
}

func TestSlotOverdueDefaultDisabledEventDeliversNothingIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	node := overdueNode(t, ctx, pool, "overdue-optin", overdueEligible("ookla"))
	at := overdueDue.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	evaluateOverdue(t, ctx, pool, at.Add(time.Minute))

	overdueWant(t, "overdue events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.overdue"), 0)
	overdueWant(t, "overdue outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, node, "test.overdue"), 0)
}

func TestSlotOverdueRecoversOnceOnFreshFailureAC2Integration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	node := overdueNode(t, ctx, pool, "overdue-recover", overdueEligible("ookla"))
	at := overdueDue.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	overdueWant(t, "open episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_at IS NULL`, node), 1)

	// Older replay, its duplicate and a manual run arrive late: none recovers.
	old := overdueBase
	overdueResult(t, ctx, pool, node, "ookla", &old, at.Add(time.Minute), false)
	overdueResult(t, ctx, pool, node, "ookla", &old, at.Add(time.Minute), false)
	overdueResult(t, ctx, pool, node, "ookla", nil, at.Add(time.Minute), true)
	evaluateOverdue(t, ctx, pool, at.Add(2*time.Minute))
	overdueWant(t, "open after replay", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_at IS NULL`, node), 1)
	overdueWant(t, "recoveries after replay", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 0)

	// An accepted result for the overdue slot does not establish that the next scheduled slot works.
	due := overdueDue
	arrived := overdueResult(t, ctx, pool, node, "ookla", &due, at.Add(3*time.Minute), false)
	evaluateOverdue(t, ctx, pool, at.Add(4*time.Minute))
	overdueWant(t, "original-slot result stored", overdueCount(t, ctx, pool, `SELECT count(*) FROM results WHERE node_id=$1 AND id=$2`, node, arrived), 1)
	overdueWant(t, "episode open after the original-slot result", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_at IS NULL`, node), 1)
	overdueWant(t, "no same-slot recovery", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 0)

	// The next eligible slot's failure counts as received and recovers exactly once.
	next := overdueDue.Add(time.Hour)
	fresh := overdueResult(t, ctx, pool, node, "ookla", &next, next.Add(time.Minute), false)
	evaluateOverdue(t, ctx, pool, next.Add(2*time.Minute))
	overdueResult(t, ctx, pool, node, "ookla", &next, next.Add(3*time.Minute), false)
	evaluateOverdue(t, ctx, pool, next.Add(4*time.Minute))
	evaluateOverdue(t, ctx, pool, next.Add(5*time.Minute)) // restart

	var reason, recovery string
	if err := pool.QueryRow(ctx, `SELECT closed_reason,recovery_result_id::text FROM measurement_slot_episodes
		WHERE node_id=$1 AND closed_at IS NOT NULL`, node).Scan(&reason, &recovery); err != nil {
		t.Fatalf("load closed episode: %v", err)
	}
	if reason != "recovered" || recovery != fresh {
		t.Fatalf("closed episode = %s/%s, want recovered/%s", reason, recovery, fresh)
	}
	overdueWant(t, "episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, node), 1)
	overdueWant(t, "unresolved overdue events", overdueCount(t, ctx, pool, overdueEventsSQL+` AND resolved_at IS NULL`, node, "test.overdue"), 0)
	overdueWant(t, "recovery events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 1)
	overdueWant(t, "recovery trigger", overdueCount(t, ctx, pool, overdueEventsSQL+` AND trigger_result_id=$3::uuid`, node, "test.on_schedule", fresh), 1)
	overdueWant(t, "overdue outbox", overdueCount(t, ctx, pool, overdueTelegramSQL, node, "test.overdue"), 1)
	overdueWant(t, "recovery outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, node, "test.on_schedule"), 1)
	overdueWant(t, "recovery telegram outbox", overdueCount(t, ctx, pool, overdueTelegramSQL, node, "test.on_schedule"), 1)
}

func TestSlotOverdueSuppressesRemovedScheduleIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	removed := overdueNode(t, ctx, pool, "removed-overdue", overdueEligible("librespeed"))
	retained := overdueNode(t, ctx, pool, "retained-overdue", overdueEligible("ookla"))
	at := overdueDue.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	overdueWant(t, "both open", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_at IS NULL`, nil), 2)
	if _, err := pool.Exec(ctx, `UPDATE measurement_slot_segments SET effective_to=$2 WHERE node_id=$1 AND effective_to IS NULL`, removed, at.Add(time.Minute)); err != nil {
		t.Fatalf("close removed schedule segment: %v", err)
	}
	evaluateOverdue(t, ctx, pool, at.Add(2*time.Minute))
	evaluateOverdue(t, ctx, pool, at.Add(3*time.Minute))
	overdueWant(t, "removed episode suppressed", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_at IS NOT NULL AND closed_reason='suppressed' AND recovery_result_id IS NULL`, removed), 1)
	overdueWant(t, "removed alert resolved", overdueCount(t, ctx, pool, overdueEventsSQL+` AND resolved_at IS NOT NULL`, removed, "test.overdue"), 1)
	overdueWant(t, "no recovery event", overdueCount(t, ctx, pool, overdueEventsSQL, removed, "test.on_schedule"), 0)
	overdueWant(t, "retained episode still open", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_at IS NULL`, retained), 1)
}

func TestSlotOverdueDelayedSkipExcusesAfterCadenceAdvanceIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	node := overdueNode(t, ctx, pool, "overdue-late-skip", overdueEligible("ookla"))
	openSQL := overdueEpisodesSQL + ` AND closed_at IS NULL`
	evaluateOverdue(t, ctx, pool, overdueDue.Add(overdueGrace))
	next := overdueDue.Add(time.Hour)
	evaluateOverdue(t, ctx, pool, next.Add(overdueGrace)) // D advanced past the episode slot
	overdueWant(t, "open after cadence advance", overdueCount(t, ctx, pool, openSQL, node), 1)

	// The skip arrives after D advanced and covers the original due slot and the latest due slot.
	if _, err := pool.Exec(ctx, `INSERT INTO measurement_slot_skips(node_id,engine,revision,from_minute,through_minute)
		VALUES ($1,'ookla',$2,$3,$4)`, node, overdueRevision, overdueDue.Unix()/60, next.Unix()/60); err != nil {
		t.Fatalf("create skip: %v", err)
	}
	evaluateOverdue(t, ctx, pool, next.Add(overdueGrace+time.Minute))
	evaluateOverdue(t, ctx, pool, next.Add(overdueGrace+2*time.Minute)) // restart
	overdueWant(t, "episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, node), 1)
	overdueWant(t, "excused closes", overdueCount(t, ctx, pool, overdueEpisodesSQL+` AND closed_reason='excused'`, node), 1)
	overdueWant(t, "unresolved overdue events", overdueCount(t, ctx, pool, overdueEventsSQL+` AND resolved_at IS NULL`, node, "test.overdue"), 0)
	overdueWant(t, "recovery events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 0)
	overdueWant(t, "recovery outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, node, "test.on_schedule"), 0)
	overdueWant(t, "overdue outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, node, "test.overdue"), 1)

	// A genuinely later missing slot outside the skip may open a new episode.
	later := next.Add(time.Hour)
	evaluateOverdue(t, ctx, pool, later.Add(overdueGrace))
	overdueWant(t, "episodes after later slot", overdueCount(t, ctx, pool, overdueEpisodesSQL, node), 2)
	overdueWant(t, "later open episode", overdueCount(t, ctx, pool, openSQL+` AND due_minute=$2`, node, later.Unix()/60), 1)
}

func TestSlotOverdueNodeDisabledEventGetsNoActivityIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	off := overdueNode(t, ctx, pool, "overdue-node-off", overdueEligible("ookla"))
	on := overdueNode(t, ctx, pool, "overdue-node-on", overdueEligible("ookla"))
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_node_settings(event_key,node_id,enabled)
		VALUES ('test.overdue',$1,false)`, off); err != nil {
		t.Fatalf("disable node event: %v", err)
	}
	at := overdueDue.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	evaluateOverdue(t, ctx, pool, at.Add(time.Minute)) // restart
	evaluateOverdue(t, ctx, pool, at.Add(time.Hour))   // next due slot

	overdueWant(t, "enabled node episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, on), 1)
	overdueWant(t, "disabled node episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, off), 0)
	for _, key := range []string{"test.overdue", "test.on_schedule"} {
		overdueWant(t, "disabled node "+key+" events", overdueCount(t, ctx, pool, overdueEventsSQL, off, key), 0)
		overdueWant(t, "disabled node "+key+" outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, off, key), 0)
	}
}

func TestSlotOverdueOffGridAndSkippedResultsDoNotRecoverIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	node := overdueNode(t, ctx, pool, "overdue-no-recover", overdueEligible("ookla"))
	openSQL := overdueEpisodesSQL + ` AND closed_at IS NULL`
	evaluateOverdue(t, ctx, pool, overdueDue.Add(overdueGrace))
	overdueWant(t, "open episodes", overdueCount(t, ctx, pool, openSQL, node), 1)

	// The next slot is skipped (not the episode slot), and a fresh result lands off the hourly grid.
	next := overdueDue.Add(time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO measurement_slot_skips(node_id,engine,revision,from_minute,through_minute)
		VALUES ($1,'ookla',$2,$3,$3)`, node, overdueRevision, next.Unix()/60); err != nil {
		t.Fatalf("create skip: %v", err)
	}
	offGrid := next.Add(30 * time.Minute)
	overdueResult(t, ctx, pool, node, "ookla", &next, next.Add(time.Minute), false)
	overdueResult(t, ctx, pool, node, "ookla", &offGrid, offGrid.Add(time.Minute), false)
	evaluateOverdue(t, ctx, pool, offGrid.Add(2*time.Minute))
	evaluateOverdue(t, ctx, pool, offGrid.Add(3*time.Minute)) // restart

	overdueWant(t, "episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, node), 1)
	overdueWant(t, "open episodes after results", overdueCount(t, ctx, pool, openSQL, node), 1)
	overdueWant(t, "unresolved overdue events", overdueCount(t, ctx, pool, overdueEventsSQL+` AND resolved_at IS NULL`, node, "test.overdue"), 1)
	overdueWant(t, "recovery events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 0)
	overdueWant(t, "recovery outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, node, "test.on_schedule"), 0)
}

// holdOverdueWriter opens a writer transaction that takes the node write lock and inserts an on-time
// result for the due slot without committing. The returned func commits it; the transaction is rolled
// back on test cleanup otherwise, so a failing test never leaves the lock held.
func holdOverdueWriter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string, due time.Time) (commit func()) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin writer: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err = tx.Exec(ctx, `SELECT id FROM nodes WHERE id=$1 FOR NO KEY UPDATE`, node); err != nil {
		t.Fatalf("writer node lock: %v", err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO results(id,node_id,engine,ts,status,error,ip,threads,manual,slot_revision,slot_minute,received_at)
		VALUES (gen_random_uuid(),$1,'ookla',$2,'failed','engine timeout',NULL,4,false,$3,$4,$2)`,
		node, due.Add(time.Second), overdueRevision, due.Unix()/60); err != nil {
		t.Fatalf("writer on-time result: %v", err)
	}
	return func() {
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit writer: %v", err)
		}
	}
}

// evaluateOverdueWithin evaluates with a hard deadline so a regression that waits on a lock fails
// instead of hanging.
func evaluateOverdueWithin(t *testing.T, ctx context.Context, pool *pgxpool.Pool, at time.Time, limit time.Duration) {
	t.Helper()
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	evaluateOverdue(t, bounded, pool, at)
}

// overdueWantActivity asserts the episode, test.overdue event and outbox row counts for one node.
func overdueWantActivity(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label, node string, episodes, events, outbox int) {
	t.Helper()
	overdueWant(t, label+" episodes", overdueCount(t, ctx, pool, overdueEpisodesSQL, node), episodes)
	overdueWant(t, label+" events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.overdue"), events)
	overdueWant(t, label+" outbox", overdueCount(t, ctx, pool, overdueOutboxSQL, node, "test.overdue"), outbox)
}

// JOOST-219: a writer holding the node lock with an uncommitted on-time result must make the evaluator
// skip that node (no episode, no alert, no waiting) while a genuinely overdue node still alerts. After the
// writer commits, re-evaluating the same due slot must not open a false alert.
func TestSlotOverdueSkipsWriterLockedNodeIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	enableOverdueEvent(t, ctx, pool)
	locked := overdueNode(t, ctx, pool, "joost219-writer-locked", overdueEligible("ookla"))
	overdue := overdueNode(t, ctx, pool, "joost219-genuinely-overdue", overdueEligible("ookla"))
	first := overdueDue.Add(overdueGrace)

	commit := holdOverdueWriter(t, ctx, pool, locked, overdueDue)

	start := time.Now()
	evaluateOverdueWithin(t, ctx, pool, first, 5*time.Second)
	if elapsed := time.Since(start); elapsed >= 4*time.Second {
		t.Fatalf("evaluation waited %s on the writer-held node lock", elapsed)
	}
	overdueWantActivity(t, ctx, pool, "before commit: locked node", locked, 0, 0, 0)
	overdueWantActivity(t, ctx, pool, "before commit: genuinely overdue node", overdue, 1, 1, 1)

	commit()
	evaluateOverdueWithin(t, ctx, pool, first.Add(time.Minute), 5*time.Second)
	overdueWantActivity(t, ctx, pool, "after commit: locked node", locked, 0, 0, 0)
	overdueWantActivity(t, ctx, pool, "after commit: genuinely overdue node", overdue, 1, 1, 1)
}

type slotNodeLockTrace func()

func (commit slotNodeLockTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "FOR NO KEY UPDATE SKIP LOCKED") {
		commit()
	}
	return ctx
}

func (slotNodeLockTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSlotOverdueClassifiesEarlierResultCommittedBeforeLockIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	node := overdueNode(t, ctx, pool, "earlier-result-committed-before-lock", overdueEligible("ookla"))
	commit := holdOverdueWriter(t, ctx, pool, node, overdueDue)
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = slotNodeLockTrace(sync.OnceFunc(commit))
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)

	later := overdueDue.Add(time.Hour)
	evaluateOverdueWithin(t, ctx, traced, later.Add(overdueGrace), 5*time.Second)
	overdueWantActivity(t, ctx, pool, "later slot", node, 1, 1, 1)
	var kind string
	if err := pool.QueryRow(ctx, `SELECT kind FROM measurement_slot_episodes WHERE node_id=$1`, node).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "late" {
		t.Fatalf("episode kind = %s, want late after the earlier result committed", kind)
	}
}

// Control: a committed on-time result never opens an episode or alert at the same evaluation time.
func TestSlotOverdueCommittedOnTimeControlIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	enableOverdueEvent(t, ctx, pool)
	control := overdueNode(t, ctx, pool, "joost219-committed-control", overdueEligible("ookla"))
	due := overdueDue
	overdueResult(t, ctx, pool, control, "ookla", &due, due.Add(time.Second), false)

	evaluateOverdueWithin(t, ctx, pool, due.Add(overdueGrace), 5*time.Second)
	overdueWantActivity(t, ctx, pool, "committed on-time control", control, 0, 0, 0)
}
