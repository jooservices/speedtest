//go:build integration

package alerts_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/alerts"
)

// firstScanDB wraps the integration pool. Its transaction scans the real rows, and the first
// successful Scan acknowledges one event on another pool connection.
type firstScanDB struct {
	alerts.DB
	after func()
	once  sync.Once
}

func (d *firstScanDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &firstScanTx{Tx: tx, db: d}, nil
}

func (d *firstScanDB) fire() {
	if d.after != nil {
		d.once.Do(d.after)
	}
}

type firstScanTx struct {
	pgx.Tx
	db *firstScanDB
}

func (t *firstScanTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := t.Tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return &firstScanRows{Rows: rows, db: t.db}, nil
}

func (t *firstScanTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return firstScanRow{Row: t.Tx.QueryRow(ctx, sql, args...), db: t.db}
}

type firstScanRow struct {
	pgx.Row
	db *firstScanDB
}

func (r firstScanRow) Scan(dest ...any) error {
	err := r.Row.Scan(dest...)
	if err == nil {
		r.db.fire()
	}
	return err
}

type firstScanRows struct {
	pgx.Rows
	db *firstScanDB
}

func (r *firstScanRows) Scan(dest ...any) error {
	err := r.Rows.Scan(dest...)
	if err == nil {
		r.db.fire()
	}
	return err
}

// TestSummaryReadsOneSnapshotDuringConcurrentAck acknowledges the newest open event on another
// connection after the summary's first scan. That response keeps the pre-update page and counts.
// A second summary, after the transaction ends, sees the acknowledgement.
func TestSummaryReadsOneSnapshotDuringConcurrentAck(t *testing.T) {
	pool, ctx := integrationDB(t)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const nodeID = "33220000-0000-4000-8000-000000000002"
	addNode(t, ctx, pool, nodeID, "JOOST-332 snapshot", now.AddDate(-4, 0, 0), 60)
	insertSummaryFixture(t, ctx, pool, nodeID, summaryFixtureRows(now))
	acked := summaryEventID(12)
	hook := &firstScanDB{DB: pool, after: func() {
		tag, err := pool.Exec(ctx, `UPDATE alert_events SET acked = true WHERE id = $1 AND acked = false`, acked)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("acknowledge %s during summary: rows=%d err=%v", acked, tag.RowsAffected(), err)
		}
	}}
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return now }
	store.DB = hook
	during, err := store.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertSummarySnapshot(t, during, 12, 8, []string{
		summaryEventID(12), summaryEventID(11), summaryEventID(1),
		summaryEventID(2), summaryEventID(3), summaryEventID(4),
	})
	store.DB = pool
	after, err := store.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertSummarySnapshot(t, after, 11, 7, []string{
		summaryEventID(11), summaryEventID(1), summaryEventID(2),
		summaryEventID(3), summaryEventID(4), summaryEventID(5),
	})
}

func assertSummarySnapshot(t *testing.T, got alerts.Summary, open, badge int, ids []string) {
	t.Helper()
	gotIDs := make([]string, len(got.Events))
	for i, event := range got.Events {
		gotIDs[i] = event.ID
	}
	if got.OpenCount != open || got.BadgeCount != badge || !slices.Equal(gotIDs, ids) {
		t.Fatalf("summary open=%d badge=%d events=%v, want open=%d badge=%d events=%v", got.OpenCount, got.BadgeCount, gotIDs, open, badge, ids)
	}
}
