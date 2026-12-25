//go:build integration

package alerts_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/notify"
)

// JOOST-219 AC3: test.overdue and its test.on_schedule recovery travel end to end
// through the real alert store, outbox and notify worker to an in-process sender.

const overdueDeliveriesSQL = `SELECT count(*) FROM notification_deliveries d
	JOIN alert_events e ON e.id::text=d.event_id::text
	WHERE e.node_id=$1::uuid AND e.event_key IN ('test.overdue','test.on_schedule')`

// overdueTemplatePlaceholders are the tokens the default templates expand.
var overdueTemplatePlaceholders = []string{"{kind}", "{due}", "{grace_minutes}", "{engine}"}

type overdueSend struct {
	channel string
	message string
}

type overdueRecorder struct {
	mu    sync.Mutex
	sends []overdueSend
}

func (r *overdueRecorder) sender() notify.Sender {
	return integrationNotificationSender(func(_ context.Context, channel, _, _, message string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.sends = append(r.sends, overdueSend{channel: channel, message: message})
		return nil
	})
}

func (r *overdueRecorder) snapshot() []overdueSend {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]overdueSend(nil), r.sends...)
}

// overdueDeliveryClock returns a worker clock that is never before the database's
// now() (rows may be stamped by DB defaults) and falls at 05:00 UTC (midday in the
// owner zone) so default quiet hours cannot hold the deliveries.
func overdueDeliveryClock(t *testing.T, ctx context.Context, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var dbNow time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatalf("read database clock: %v", err)
	}
	floor := dbNow.UTC().Add(time.Minute)
	at := time.Date(floor.Year(), floor.Month(), floor.Day(), 5, 0, 0, 0, time.UTC)
	for !at.After(floor) {
		at = at.Add(24 * time.Hour)
	}
	return at
}

// pumpOverdue advances the worker clock and drains the outbox and due deliveries.
func pumpOverdue(t *testing.T, ctx context.Context, worker *notify.Store, clock *time.Time) {
	t.Helper()
	*clock = clock.Add(time.Minute)
	for i := 0; ; i++ {
		if i >= 20 {
			t.Fatal("consume did not drain the outbox")
		}
		consumed, err := worker.Consume(ctx)
		if err != nil {
			t.Fatalf("consume: %v", err)
		}
		if !consumed {
			break
		}
	}
	for i := 0; ; i++ {
		if i >= 20 {
			t.Fatal("dispatch did not drain due deliveries")
		}
		dispatched, err := worker.Dispatch(ctx)
		if err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		if !dispatched {
			break
		}
	}
}

// checkOverdueSend never prints message content, only what was wrong with it.
func checkOverdueSend(t *testing.T, label, title string, s overdueSend) {
	t.Helper()
	if s.channel != "telegram" {
		t.Fatalf("%s channel = %q, want telegram", label, s.channel)
	}
	if strings.TrimSpace(s.message) == "" {
		t.Fatalf("%s message is empty", label)
	}
	if !strings.Contains(s.message, title) {
		t.Fatalf("%s message does not carry the %q title", label, title)
	}
	if !strings.Contains(strings.ToLower(s.message), "ookla") {
		t.Fatalf("%s message does not name the ookla engine", label)
	}
	for _, placeholder := range overdueTemplatePlaceholders {
		if strings.Contains(s.message, placeholder) {
			t.Fatalf("%s message leaves %s unexpanded", label, placeholder)
		}
	}
}

func TestSlotOverdueDeliveredOnceAndRecoveredOnceAC3Integration(t *testing.T) {
	pool, ctx := integrationDB(t)
	enableOverdueEvent(t, ctx, pool)
	rec := &overdueRecorder{}
	store, worker := integrationAlertStores(t, pool, []string{"telegram"}, rec.sender())
	clock := overdueDeliveryClock(t, ctx, pool)
	worker.Now = func() time.Time { return clock }
	node := overdueNode(t, ctx, pool, "overdue-deliver", overdueEligible("ookla"))

	// Opens once at grace; a second cycle must not add another alert.
	at := overdueDue.Add(overdueGrace)
	evaluateOverdue(t, ctx, pool, at)
	evaluateOverdue(t, ctx, pool, at.Add(time.Minute))
	overdueWant(t, "overdue events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.overdue"), 1)
	overdueWant(t, "overdue telegram outbox", overdueCount(t, ctx, pool, overdueTelegramSQL, node, "test.overdue"), 1)
	pumpOverdue(t, ctx, worker, &clock)
	overdueWant(t, "sends after overdue", len(rec.snapshot()), 1)

	// The next eligible slot's result recovers exactly once, even across restarts.
	next := overdueDue.Add(time.Hour)
	fresh := overdueResult(t, ctx, pool, node, "ookla", &next, next.Add(time.Minute), false)
	evaluateOverdue(t, ctx, pool, next.Add(2*time.Minute))
	evaluateOverdue(t, ctx, pool, next.Add(3*time.Minute))
	overdueWant(t, "recovery events", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 1)
	overdueWant(t, "recovery trigger", overdueCount(t, ctx, pool, overdueEventsSQL+` AND trigger_result_id=$3::uuid`, node, "test.on_schedule", fresh), 1)
	overdueWant(t, "recovery telegram outbox", overdueCount(t, ctx, pool, overdueTelegramSQL, node, "test.on_schedule"), 1)
	pumpOverdue(t, ctx, worker, &clock)
	overdueWant(t, "sends after recovery", len(rec.snapshot()), 2)

	// A second fresh result for the same slot after recovery, plus extra cycles, must not reopen, re-recover or resend.
	overdueResult(t, ctx, pool, node, "ookla", &next, next.Add(150*time.Second), false)
	evaluateOverdue(t, ctx, pool, next.Add(4*time.Minute))
	pumpOverdue(t, ctx, worker, &clock)
	pumpOverdue(t, ctx, worker, &clock)
	sends := rec.snapshot()
	overdueWant(t, "sends after extra cycles", len(sends), 2)
	overdueWant(t, "delivery rows", overdueCount(t, ctx, pool, overdueDeliveriesSQL, node), 2)
	overdueWant(t, "overdue events after second result", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.overdue"), 1)
	overdueWant(t, "recovery events after second result", overdueCount(t, ctx, pool, overdueEventsSQL, node, "test.on_schedule"), 1)

	checkOverdueSend(t, "overdue", "Test overdue", sends[0])
	checkOverdueSend(t, "recovery", "Tests back on schedule", sends[1])
	if sends[0].message == sends[1].message {
		t.Fatal("overdue and recovery messages are identical")
	}
	checkOverdueActivity(t, ctx, store, node)
}

// checkOverdueActivity reads both schedule rows through the public ListEvents API: each carries only the narrow
// schedule projection, and the opening's expected time is the missed slot in UTC.
func checkOverdueActivity(t *testing.T, ctx context.Context, store *alerts.Store, node string) {
	t.Helper()
	events, _, err := store.ListEvents(ctx, alerts.EventFilter{NodeID: node}, 1, 50)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	found := map[string]*alerts.ScheduleActivity{}
	for _, e := range events {
		if e.Schedule == nil {
			continue
		}
		if found[e.Schedule.Event] != nil {
			t.Fatalf("more than one %s activity row", e.Schedule.Event)
		}
		found[e.Schedule.Event] = e.Schedule
	}
	for _, key := range []string{"test.overdue", "test.on_schedule"} {
		s := found[key]
		if s == nil {
			t.Fatalf("%s row has no schedule projection", key)
		}
		if s.Engine != "ookla" || (s.Kind != "late" && s.Kind != "never_measured") {
			t.Fatalf("%s schedule = %+v, want ookla engine and late or never_measured kind", key, *s)
		}
		if _, err := time.Parse(time.RFC3339, s.DueAt); err != nil || !strings.HasSuffix(s.DueAt, "Z") {
			t.Fatalf("%s dueAt %q is not UTC RFC 3339", key, s.DueAt)
		}
	}
	if want := overdueDue.UTC().Format(time.RFC3339); found["test.overdue"].DueAt != want {
		t.Fatalf("overdue dueAt = %q, want %q", found["test.overdue"].DueAt, want)
	}
}
