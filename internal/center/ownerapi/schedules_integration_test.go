//go:build integration

package ownerapi

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/notify"
	"github.com/jooservices/speedtest/internal/center/schedules"
)

func scheduleStore(t *testing.T) (*Store, func(string) map[string]any) {
	t.Helper()
	pool, ctx := openPool(t)
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	s := &Store{DB: pool, Now: func() time.Time { return now }}
	fresh := now
	a := seedNode(t, ctx, pool, 1, "alpha", &fresh)
	b := seedNode(t, ctx, pool, 2, "bravo", &fresh)
	seedNode(t, ctx, pool, 3, "charlie", &fresh)
	// alpha has history: each run moved 1000 bytes down and 500 up; one failed run must not count.
	seedResult(t, ctx, pool, 1, a, now.Add(-time.Hour), "ok", "203.0.113.5")
	seedResult(t, ctx, pool, 2, a, now.Add(-2*time.Hour), "ok", "203.0.113.5")
	seedResult(t, ctx, pool, 3, a, now.Add(-3*time.Hour), "failed", "203.0.113.5")
	if _, err := pool.Exec(ctx, `UPDATE nodes SET enabled=false WHERE id=$1`, b); err != nil {
		t.Fatal(err)
	}
	return s, func(id string) map[string]any {
		view, _, err := s.Schedule(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
}

func nodeViews(t *testing.T, data map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, n := range data["nodes"].([]map[string]any) {
		out[n["nodeId"].(string)] = n
	}
	return out
}

func TestSchedulesViewNextRunUsageAndClashes(t *testing.T) {
	s, _ := scheduleStore(t)
	ctx := t.Context()
	data, etag, err := s.Schedules(ctx)
	if err != nil || etag == "" {
		t.Fatalf("schedules: %v %q", err, etag)
	}
	rules := data["rules"].(map[string]any)
	if rules["stagger"] != true || rules["maxConcurrent"] != 1 || rules["quiet"].(map[string]any)["timezone"] != "UTC" {
		t.Fatalf("default rules = %v", rules)
	}
	nodes := nodeViews(t, data)
	alpha := nodes[uid(1)]
	// interval 30 offset 3 after 12:00 -> 12:03.
	if alpha["nextRun"] != "2026-11-03T12:03:00Z" || len(alpha["upcoming"].([]string)) != 10 {
		t.Fatalf("alpha next run = %v upcoming %d", alpha["nextRun"], len(alpha["upcoming"].([]string)))
	}
	if alpha["bytesPerDay"] != 1500.0*48 || alpha["bytesPerMonth"] != 1500.0*48*30 {
		t.Fatalf("alpha usage = %v / %v (failed runs must not count)", alpha["bytesPerDay"], alpha["bytesPerMonth"])
	}
	if charlie := nodes[uid(3)]; charlie["bytesPerDay"] != 0.0 || charlie["nextRun"] == nil {
		t.Fatalf("a node without history has no usage estimate: %v", charlie)
	}
	if bravo := nodes[uid(2)]; bravo["nextRun"] != nil || len(bravo["upcoming"].([]string)) != 0 || bravo["bytesPerDay"] != 0.0 {
		t.Fatalf("a paused node has no next run: %v", bravo)
	}
	// alpha (3) and charlie (9) start 6 minutes apart (no clash); bravo is paused, so no clash at all.
	if clashes := data["clashes"].([]map[string]any); len(clashes) != 0 {
		t.Fatalf("clashes = %v", clashes)
	}
	one, tag, err := s.Schedule(ctx, uid(1))
	if err != nil || tag != `"schedule-1"` || one["nodeId"] != uid(1) {
		t.Fatalf("one schedule: %v %q %v", one, tag, err)
	}
	if _, _, err := s.Schedule(ctx, uid(99)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown node = %v", err)
	}
	if _, _, err := s.Schedule(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("malformed id = %v", err)
	}
}

func TestReplaceScheduleClampsAndChecksPreconditions(t *testing.T) {
	s, _ := scheduleStore(t)
	ctx := t.Context()
	view, tag, err := s.ReplaceSchedule(ctx, uid(1), ScheduleInput{Interval: 10, Offset: 25, Enabled: true}, `"schedule-1"`)
	if err != nil || tag != `"schedule-2"` {
		t.Fatalf("replace: %v %q", err, tag)
	}
	if cfg := view["config"].(map[string]any); cfg["interval"] != 10 || cfg["offset"] != 9 || cfg["enabled"] != true {
		t.Fatalf("offset must clamp below the interval: %v", cfg)
	}
	if _, _, err := s.ReplaceSchedule(ctx, uid(1), ScheduleInput{Interval: 10, Offset: 0, Enabled: true}, `"schedule-1"`); !errors.Is(err, ErrStale) {
		t.Fatalf("stale tag = %v", err)
	}
	off, _, err := s.ReplaceSchedule(ctx, uid(1), ScheduleInput{Interval: 10, Offset: 0, Enabled: false}, tag)
	if err != nil || off["nextRun"] != nil || off["bytesPerDay"] != 0.0 {
		t.Fatalf("a disabled schedule has no next run or usage: %v %v", off, err)
	}
	for _, bad := range []ScheduleInput{{Interval: 4, Enabled: true}, {Interval: 1441, Enabled: true}, {Interval: 30, Offset: -1, Enabled: true}} {
		if _, _, err := s.ReplaceSchedule(ctx, uid(1), bad, `"schedule-3"`); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v = %v", bad, err)
		}
	}
	if _, _, err := s.ReplaceSchedule(ctx, uid(99), ScheduleInput{Interval: 30, Enabled: true}, `"schedule-1"`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown node = %v", err)
	}
	if _, _, err := s.ReplaceSchedule(ctx, "x", ScheduleInput{Interval: 30, Enabled: true}, `"schedule-1"`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("malformed id = %v", err)
	}
	// The collection tag moves when a single schedule changes.
	_, before, _ := s.Schedules(ctx)
	if _, _, err := s.ReplaceSchedule(ctx, uid(3), ScheduleInput{Interval: 30, Offset: 1, Enabled: true}, `"schedule-1"`); err != nil {
		t.Fatal(err)
	}
	if _, after, _ := s.Schedules(ctx); after == before {
		t.Fatal("the collection ETag must change with a schedule")
	}
}

func TestWidenedOrPausedSchedulePublishesBandwidthEventIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	now := time.Now().UTC()
	store := &Store{DB: pool, Now: func() time.Time { return now }, Events: &notify.Store{DB: pool}}
	seedNode(t, ctx, pool, 21, "schedule-budget", &now)
	if _, _, err := store.ReplaceSchedule(ctx, uid(21), ScheduleInput{Interval: 60, Offset: 0, Enabled: true}, `"schedule-1"`); err != nil {
		t.Fatal("widen schedule:", err)
	}
	if _, _, err := store.ReplaceSchedule(ctx, uid(21), ScheduleInput{Interval: 60, Offset: 0, Enabled: false}, `"schedule-2"`); err != nil {
		t.Fatal("pause schedule:", err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM alert_events WHERE event_key='bandwidth.interval_widened' AND node_id=$1`, uid(21)).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("interval event rows = %d %v, want widening and pause", rows, err)
	}
	var deliveries int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id WHERE e.event_key='bandwidth.interval_widened' AND e.node_id=$1`, uid(21)).Scan(&deliveries); err != nil || deliveries != 2 {
		t.Fatalf("interval event deliveries = %d %v, want 2", deliveries, err)
	}
}

func TestReplaceRulesStaggersAndAppliesQuietHours(t *testing.T) {
	s, _ := scheduleStore(t)
	ctx := t.Context()
	// Put alpha and charlie 2 minutes apart so a clash exists.
	if _, _, err := s.ReplaceSchedule(ctx, uid(3), ScheduleInput{Interval: 30, Offset: 4, Enabled: true}, `"schedule-1"`); err != nil {
		t.Fatal(err)
	}
	data, tag, err := s.Schedules(ctx)
	if err != nil || len(data["clashes"].([]map[string]any)) != 1 {
		t.Fatalf("expected one clash: %v %v", data["clashes"], err)
	}
	if _, _, err := s.ReplaceRules(ctx, ScheduleRules{Stagger: false, MaxConcurrent: 1}, `"old"`); !errors.Is(err, ErrStale) {
		t.Fatalf("stale rules = %v", err)
	}
	for _, bad := range []ScheduleRules{{MaxConcurrent: 0}, {MaxConcurrent: 6}, {MaxConcurrent: 1, Quiet: schedules.Quiet{Start: "22:00"}}, {MaxConcurrent: 1, Quiet: schedules.Quiet{Start: "22:00", End: "22:00"}}} {
		if _, _, err := s.ReplaceRules(ctx, bad, tag); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v = %v", bad, err)
		}
	}
	rules, newTag, err := s.ReplaceRules(ctx, ScheduleRules{Stagger: true, MaxConcurrent: 1,
		Quiet: schedules.Quiet{Start: "13:00", End: "14:00", Timezone: "UTC"}}, tag)
	if err != nil || newTag == tag || rules["maxConcurrent"] != 1 || rules["quiet"].(map[string]any)["quietStart"] != "13:00" {
		t.Fatalf("rules: %v %q %v", rules, newTag, err)
	}
	data, _, _ = s.Schedules(ctx)
	if len(data["clashes"].([]map[string]any)) != 0 {
		t.Fatalf("stagger must remove clashes: %v", data["clashes"])
	}
	nodes := nodeViews(t, data)
	// Three nodes at interval 30 -> offsets 0, 10, 20 by id order (bravo is paused but still spread).
	for id, want := range map[string]int{uid(1): 0, uid(2): 10, uid(3): 20} {
		if got := nodes[id]["config"].(map[string]any)["offset"]; got != want {
			t.Errorf("%s offset = %v, want %d", id, got, want)
		}
	}
	for _, run := range nodes[uid(1)]["upcoming"].([]string) {
		if run >= "2026-11-03T13:00:00Z" && run < "2026-11-03T14:00:00Z" {
			t.Fatalf("upcoming run %s falls in the quiet window", run)
		}
	}
	// 48 runs a day, 2 of them inside the quiet hour.
	if got := nodes[uid(1)]["bytesPerDay"]; got != 1500.0*46 {
		t.Fatalf("quiet hours reduce the daily estimate: %v", got)
	}
	// Agents learn about it through the schedule revision they are served.
	var rev int64
	if err := s.DB.QueryRow(ctx, `SELECT revision FROM schedules WHERE node_id=$1`, uid(1)).Scan(&rev); err != nil || rev < 3 {
		t.Fatalf("schedule revision = %d %v", rev, err)
	}
	var tz string
	if err := s.DB.QueryRow(ctx, `SELECT value #>> '{}' FROM settings WHERE key='quietEnd'`).Scan(&tz); err != nil || tz != "14:00" {
		t.Fatalf("persisted quiet end = %q %v", tz, err)
	}
}

func TestStaggerEndpoint(t *testing.T) {
	s, _ := scheduleStore(t)
	ctx := t.Context()
	_, tag, _ := s.Schedules(ctx)
	if _, _, err := s.Stagger(ctx, `"nope"`); !errors.Is(err, ErrStale) {
		t.Fatalf("stale stagger = %v", err)
	}
	data, newTag, err := s.Stagger(ctx, tag)
	if err != nil || newTag == tag {
		t.Fatalf("stagger: %v %q", err, newTag)
	}
	nodes := nodeViews(t, data)
	if nodes[uid(1)]["config"].(map[string]any)["offset"] != 0 || nodes[uid(2)]["config"].(map[string]any)["offset"] != 10 || nodes[uid(3)]["config"].(map[string]any)["offset"] != 20 {
		t.Fatalf("offsets = %v", nodes)
	}
	// Repeating it with the new tag changes nothing.
	again, sameTag, err := s.Stagger(ctx, newTag)
	if err != nil || sameTag != newTag || len(nodeViews(t, again)) != 3 {
		t.Fatalf("idempotent stagger: %v %q", err, sameTag)
	}
}

// assertPrimaryMirror checks that the legacy mirror carries the primary engine tuple and revision.
func assertPrimaryMirror(t *testing.T, s *Store, id string) {
	t.Helper()
	var same bool
	err := s.DB.QueryRow(t.Context(), `SELECT (s.revision,s.interval_minutes,s.offset_minutes,s.enabled)=(e.revision,e.interval_minutes,e.offset_minutes,e.enabled)
	 FROM schedules s JOIN nodes n ON n.id=s.node_id JOIN engine_schedules e ON e.node_id=n.id AND e.engine=n.primary_engine
	 WHERE s.node_id=$1`, id).Scan(&same)
	if err != nil || !same {
		t.Fatalf("mirror of %s diverged from the primary engine schedule: %v", id, err)
	}
}

// inTx runs fn in a committed transaction; the store DB exposes Begin but not Exec.
func inTx(t *testing.T, s *Store, fn func(pgx.Tx) error) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = fn(tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// makeLibreSpeedPrimary declares LibreSpeed through a real heartbeat (seeded nodes only run Ookla),
// copies the legacy tuple onto the LibreSpeed row and makes it primary.
func makeLibreSpeedPrimary(t *testing.T, s *Store, id string) {
	t.Helper()
	pool, ok := s.DB.(*pgxpool.Pool)
	if !ok {
		t.Fatalf("store DB is %T, want *pgxpool.Pool", s.DB)
	}
	agent := &agentapi.Postgres{Pool: pool}
	if _, err := agent.Heartbeat(t.Context(), id, agentapi.Heartbeat{Agent: "agent/1", Engines: []string{"ookla", "librespeed"}}); err != nil {
		t.Fatal(err)
	}
	inTx(t, s, func(tx pgx.Tx) error { return promoteLibreSpeed(t, tx, id) })
}

// promoteLibreSpeed requires an enabled primary whose offset is off the 10-minute stagger grid,
// so a stagger must rewrite it.
func promoteLibreSpeed(t *testing.T, tx pgx.Tx, id string) error {
	ctx := t.Context()
	var offset int
	var enabled bool
	if err := tx.QueryRow(ctx, `INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision)
	 SELECT node_id,'librespeed',interval_minutes,offset_minutes,enabled,revision FROM schedules WHERE node_id=$1
	 ON CONFLICT (node_id,engine) DO UPDATE SET interval_minutes=EXCLUDED.interval_minutes,offset_minutes=EXCLUDED.offset_minutes,enabled=EXCLUDED.enabled,revision=EXCLUDED.revision
	 RETURNING offset_minutes,enabled`, id).Scan(&offset, &enabled); err != nil {
		return err
	}
	if !enabled || offset%10 == 0 {
		return fmt.Errorf("librespeed row of %s: offset=%d enabled=%t, want enabled and off-grid", id, offset, enabled)
	}
	tag, err := tx.Exec(ctx, `UPDATE nodes SET primary_engine='librespeed' WHERE id=$1`, id)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("primary engine of %s not updated", id)
	}
	return err
}

// budgetChangePrimary mimics the budget controller, which edits only the primary engine row.
func budgetChangePrimary(t *testing.T, s *Store, id string, interval int) {
	t.Helper()
	inTx(t, s, func(tx pgx.Tx) error {
		ctx := t.Context()
		var before, after int
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT e.interval_minutes FROM engine_schedules e JOIN nodes n ON n.id=e.node_id AND e.engine=n.primary_engine
		 WHERE e.node_id=$1`, id).Scan(&before); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE engine_schedules e SET interval_minutes=$2 FROM nodes n
		 WHERE n.id=e.node_id AND e.engine=n.primary_engine AND e.node_id=$1 RETURNING e.interval_minutes,e.enabled`, id, interval).Scan(&after, &enabled); err != nil {
			return err
		}
		if before == interval || after != interval || !enabled {
			return fmt.Errorf("budget change on %s: interval %d -> %d (want %d), enabled=%t", id, before, after, interval, enabled)
		}
		return nil
	})
}

func TestStaggerAndRulesKeepBudgetChangedPrimaryMirror(t *testing.T) {
	s, _ := scheduleStore(t)
	ctx := t.Context()
	makeLibreSpeedPrimary(t, s, uid(3))
	budgetChangePrimary(t, s, uid(3), 60)
	_, tag, err := s.Schedules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Stagger(ctx, tag); err != nil {
		t.Fatalf("stagger with a budget-changed primary: %v", err)
	}
	assertPrimaryMirror(t, s, uid(3))
	budgetChangePrimary(t, s, uid(3), 120)
	if _, tag, err = s.Schedules(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ReplaceRules(ctx, ScheduleRules{Stagger: true, MaxConcurrent: 1}, tag); err != nil {
		t.Fatalf("rules with a budget-changed primary: %v", err)
	}
	assertPrimaryMirror(t, s, uid(3))
}

// seedExhaustedWidenBudget inserts a node-scoped widening budget for the fixed November 2026 period
// and monthly usage that already exceeds it.
func seedExhaustedWidenBudget(t *testing.T, s *Store, id string) {
	t.Helper()
	inTx(t, s, func(tx pgx.Tx) error {
		ctx := t.Context()
		if _, err := tx.Exec(ctx, `INSERT INTO usage_budgets(scope_key,node_id,monthly_bytes,action,widen_multiplier)
		 VALUES ($1,$2,1000,'widen',2)`, id, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO usage_monthly_totals(period_start,node_id,engine,bytes_down,bytes_up)
		 VALUES (DATE '2026-11-01',$1,'librespeed',1500,500)
		 ON CONFLICT (period_start,node_id,engine) DO UPDATE SET bytes_down=EXCLUDED.bytes_down,bytes_up=EXCLUDED.bytes_up`, id)
		return err
	})
}

type primarySchedule struct {
	interval, offset int
	enabled          bool
	revision         int64
}

// loadPrimarySchedule reads the effective schedule of the node's primary engine.
func loadPrimarySchedule(t *testing.T, s *Store, id string) primarySchedule {
	t.Helper()
	var p primarySchedule
	if err := s.DB.QueryRow(t.Context(), `SELECT e.interval_minutes,e.offset_minutes,e.enabled,e.revision
	 FROM engine_schedules e JOIN nodes n ON n.id=e.node_id AND e.engine=n.primary_engine WHERE e.node_id=$1`, id).Scan(&p.interval, &p.offset, &p.enabled, &p.revision); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReplaceScheduleReconcilesExhaustedWidenBudgetOnPrimary(t *testing.T) {
	s, _ := scheduleStore(t)
	ctx := t.Context()
	makeLibreSpeedPrimary(t, s, uid(3))
	seedExhaustedWidenBudget(t, s, uid(3))
	before := loadPrimarySchedule(t, s, uid(3))
	_, tag, err := s.Schedule(ctx, uid(3))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ReplaceSchedule(ctx, uid(3), ScheduleInput{Interval: 60, Offset: 7, Enabled: true}, tag); err != nil {
		t.Fatalf("replace with an exhausted widening budget: %v", err)
	}
	got := loadPrimarySchedule(t, s, uid(3))
	if got.interval != 120 || got.offset != 7 || !got.enabled || got.revision <= before.revision {
		t.Fatalf("primary schedule = %+v (before %+v), want widened 120/7 enabled with a newer revision", got, before)
	}
	var original, applied int
	if err = s.DB.QueryRow(ctx, `SELECT original_interval_minutes,applied_interval_minutes FROM usage_budget_overrides
	 WHERE node_id=$1 AND engine='librespeed' AND period_start=DATE '2026-11-01'`, uid(3)).Scan(&original, &applied); err != nil {
		t.Fatalf("budget override: %v", err)
	}
	if original != 60 || applied != 120 {
		t.Fatalf("override original=%d applied=%d, want 60 and 120", original, applied)
	}
	assertPrimaryMirror(t, s, uid(3))
}
