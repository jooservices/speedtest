//go:build integration

package report_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jooservices/speedtest/internal/center/report"
)

// latePool is a real pool that commits one late result from another connection after the report transaction's
// first query, the window in which a concurrent ingest could split row totals from enrichment.
type latePool struct {
	*pgxpool.Pool
	late    func()
	options []pgx.TxOptions
}

// Query fails, so any report read outside the snapshot breaks the test instead of passing silently.
func (p *latePool) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("report read outside its snapshot")
}

func (p *latePool) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	p.options = append(p.options, options)
	tx, err := p.Pool.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return &lateTx{Tx: tx, pool: p}, nil
}

type lateTx struct {
	pgx.Tx
	pool    *latePool
	queries int
}

// Query runs the late commit once, after the row query has finished and before the first enrichment query.
func (t *lateTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.queries++
	if t.queries == 2 && t.pool.late != nil {
		late := t.pool.late
		t.pool.late = nil
		late()
	}
	return t.Tx.Query(ctx, sql, args...)
}

func TestBuildReadsOneSnapshot(t *testing.T) {
	pool, ctx := openPool(t)
	node, _, _, _, _, fpt := reportFixture(t, ctx, pool)
	db := &latePool{Pool: pool}
	db.late = func() {
		reportResult(t, ctx, pool, 1007, node, "2026-10-12T10:00:00Z", "ok", "203.0.113.91", "203.0.113.91", 250.0)
	}
	store := &report.Store{DB: db, Now: func() time.Time { return time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC) }}
	first := snapshotRow(t, ctx, store, fpt, node)
	if db.late != nil {
		t.Fatal("late commit was not injected")
	}
	if second := snapshotRow(t, ctx, store, fpt, node); second.Tests != first.Tests+1 {
		t.Fatalf("late result must appear in the next report: %d then %d tests", first.Tests, second.Tests)
	}
	want := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if len(db.options) != 2 || db.options[0] != want || db.options[1] != want {
		t.Fatalf("snapshot options %+v", db.options)
	}
}

// snapshotRow builds October and checks that the plan periods account for exactly the row's tests.
func snapshotRow(t *testing.T, ctx context.Context, store *report.Store, ispID, node string) report.Row {
	t.Helper()
	got, err := store.Build(ctx, "2026-10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	row := rowFor(t, got, &ispID, node)
	covered := 0
	for _, p := range row.PlanPeriods {
		covered += p.Tests
	}
	if covered != row.Tests {
		t.Fatalf("plan periods cover %d of %d tests", covered, row.Tests)
	}
	return row
}
