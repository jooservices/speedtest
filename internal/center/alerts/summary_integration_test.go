//go:build integration

package alerts_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/alerts"
)

// TestAlertSummaryBootstrapCountsIntegration pins the badge threshold to Store.Now and checks that
// open and badge counts include rows outside the six transported events. Activity still returns the
// ancient acknowledged row and the ancient unresolved row.
func TestAlertSummaryBootstrapCountsIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const nodeID = "33200000-0000-4000-8000-000000000001"
	addNode(t, ctx, pool, nodeID, "JOOST-332 summary", now.AddDate(-4, 0, 0), 60)
	rows := summaryFixtureRows(now)
	insertSummaryFixture(t, ctx, pool, nodeID, rows)

	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return now }
	got, err := store.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []string{
		summaryEventID(12), summaryEventID(11), summaryEventID(1),
		summaryEventID(2), summaryEventID(3), summaryEventID(4),
	}
	const wantOpen, wantBadge = 12, 8
	gotIDs := alertEventIDs(got.Events)
	if got.OpenCount != wantOpen || got.BadgeCount != wantBadge || !slices.Equal(gotIDs, wantIDs) || len(got.Events) != 6 {
		t.Fatalf("summary open=%d badge=%d events=%v, want open=%d badge=%d events=%v", got.OpenCount, got.BadgeCount, gotIDs, wantOpen, wantBadge, wantIDs)
	}

	page, total, err := store.ListEvents(ctx, alerts.EventFilter{Unacked: "true"}, 1, 6)
	if err != nil || total != got.OpenCount || !slices.Equal(alertEventIDs(page), gotIDs) {
		t.Fatalf("ListEvents page=%v total=%d err=%v, summary events=%v open=%d", alertEventIDs(page), total, err, gotIDs, got.OpenCount)
	}
	all, allTotal, err := store.ListEvents(ctx, alerts.EventFilter{State: "all"}, 1, 50)
	ackedID, ancientID := summaryEventID(10), summaryEventID(8)
	if err != nil || allTotal != len(rows) || !slices.Contains(alertEventIDs(all), ackedID) || !slices.Contains(alertEventIDs(all), ancientID) {
		t.Fatalf("activity total=%d ids=%v err=%v, want %d including %s and %s", allTotal, alertEventIDs(all), err, len(rows), ackedID, ancientID)
	}
}

type summaryFixture struct {
	id       string
	ts       time.Time
	severity string
	resolved *time.Time
	acked    bool
}

func summaryEventID(n int) string {
	return fmt.Sprintf("33210000-0000-4000-8000-%012d", n)
}

func summaryFixtureRows(now time.Time) []summaryFixture {
	cutoff := now.Add(-72 * time.Hour)
	justAfter := cutoff.Add(time.Microsecond)
	justBefore := cutoff.Add(-time.Microsecond)
	recentResolved := now.Add(-30 * time.Minute)
	return []summaryFixture{
		{id: summaryEventID(12), ts: now, severity: "warn", acked: false},
		{id: summaryEventID(11), ts: now, severity: "crit", acked: false},
		{id: summaryEventID(1), ts: now.Add(-time.Hour), severity: "info", acked: false},
		{id: summaryEventID(2), ts: now.Add(-2 * time.Hour), severity: "warn", resolved: &recentResolved, acked: false},
		{id: summaryEventID(3), ts: now.Add(-3 * time.Hour), severity: "crit", acked: false},
		{id: summaryEventID(4), ts: now.Add(-4 * time.Hour), severity: "warn", acked: false},
		{id: summaryEventID(5), ts: now.Add(-5 * time.Hour), severity: "crit", acked: false},
		{id: summaryEventID(6), ts: cutoff, severity: "warn", resolved: &justAfter, acked: false},
		{id: summaryEventID(7), ts: cutoff.Add(-time.Hour), severity: "crit", resolved: &cutoff, acked: false},
		{id: summaryEventID(13), ts: cutoff.Add(-2 * time.Hour), severity: "warn", resolved: &justBefore, acked: false},
		{id: summaryEventID(8), ts: now.AddDate(-2, 0, 0), severity: "warn", acked: false},
		{id: summaryEventID(9), ts: now.AddDate(-3, 0, 0), severity: "info", acked: false},
		{id: summaryEventID(10), ts: now.AddDate(-4, 0, 0), severity: "crit", acked: true},
	}
}

func insertSummaryFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, nodeID string, rows []summaryFixture) {
	t.Helper()
	for _, row := range rows {
		if _, err := pool.Exec(ctx, `INSERT INTO alert_events(id,node_id,severity,ts,resolved_at,title,detail,acked)
			VALUES ($1,$2,$3,$4,$5,$6,'',$7)`, row.id, nodeID, row.severity, row.ts, row.resolved, row.id, row.acked); err != nil {
			t.Fatalf("insert summary event %s: %v", row.id, err)
		}
	}
}
