//go:build integration

package db_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
)

const (
	priorVersion       = 44
	baselineVersion    = 45
	transitionsVersion = 47
)

const (
	transitionsZero = `SELECT array_agg(outcome || ':' || total ORDER BY outcome) = ARRAY['failed:0','uncertain:0'] FROM notification_delivery_transitions`
	rowsIntact      = `SELECT count(*) = 3 AND count(*) FILTER (WHERE status = 'submitted' AND service_receipt_id = $1::uuid) = 1 FROM notification_deliveries`
)

func TestAC2AC3NotificationTransitionMigration(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	expectTransitionVersionApplied(t, ctx, pool)
	migrateDownTo(t, ctx, pool, baselineVersion)
	expectBaselineJournal(t, ctx, pool)
	exec(t, ctx, pool, `INSERT INTO notification_deliveries (id, channel, status, service_route, service_may_have_posted, service_receipt_id) VALUES
		(gen_random_uuid(), 'telegram', 'submitted', true, true, gen_random_uuid()),
		(gen_random_uuid(), 'email', 'failed', false, false, NULL),
		(gen_random_uuid(), 'email', 'pending', false, false, NULL)`)
	var receipt string
	var before, after time.Time
	scanOne(t, ctx, pool, `SELECT service_receipt_id::text FROM notification_deliveries WHERE status = 'submitted'`, &receipt)
	scanOne(t, ctx, pool, `SELECT clock_timestamp()`, &before)
	dbtest.MigrateUp(t, pool)
	scanOne(t, ctx, pool, `SELECT clock_timestamp()`, &after)
	expectTransitionVersionApplied(t, ctx, pool)
	expectSQL(t, ctx, pool, `SELECT submitted_at BETWEEN $1 AND $2 FROM notification_deliveries WHERE status = 'submitted'`, before, after)
	expectSQL(t, ctx, pool, `SELECT count(*) = 2 FROM notification_deliveries WHERE status IN ('failed','pending') AND submitted_at IS NULL`)
	expectSQL(t, ctx, pool, rowsIntact, receipt)
	expectSQL(t, ctx, pool, transitionsZero)
	expectRejected(t, ctx, pool, `INSERT INTO notification_delivery_transitions (outcome, total) VALUES ('sent', 0)`)
	expectRejected(t, ctx, pool, `UPDATE notification_delivery_transitions SET total = -1 WHERE outcome = 'failed'`)
	migrateDownTo(t, ctx, pool, baselineVersion)
	expectBaselineJournal(t, ctx, pool)
	expectSQL(t, ctx, pool, rowsIntact, receipt)
	dbtest.MigrateUp(t, pool)
	expectTransitionVersionApplied(t, ctx, pool)
	expectSQL(t, ctx, pool, transitionsZero)
	expectSQL(t, ctx, pool, `SELECT submitted_at IS NOT NULL FROM notification_deliveries WHERE status = 'submitted'`)
}

func migrateDownTo(t *testing.T, ctx context.Context, p *pgxpool.Pool, target int64) {
	t.Helper()
	if err := db.MigrateDownTo(ctx, p, target); err != nil {
		t.Fatal(err)
	}
}

func expectTransitionVersionApplied(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	expectSQL(t, ctx, p, `SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)`, transitionsVersion)
}

// expectBaselineJournal proves the journal holds 44 and 45 as applied, 47 absent, and no transition schema.
func expectBaselineJournal(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	expectSQL(t, ctx, p, `SELECT count(*) FILTER (WHERE version_id = $1 AND is_applied) = 1 AND count(*) FILTER (WHERE version_id = $2 AND is_applied) = 1 AND count(*) FILTER (WHERE version_id = $3 AND is_applied) = 0 AND max(version_id) FILTER (WHERE is_applied) = $2 FROM goose_db_version`, priorVersion, baselineVersion, transitionsVersion)
	expectSQL(t, ctx, p, `SELECT to_regclass('notification_delivery_transitions') IS NULL AND NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'notification_deliveries' AND column_name = 'submitted_at')`)
}

func scanOne(t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string, dst any) {
	t.Helper()
	if err := p.QueryRow(ctx, sql).Scan(dst); err != nil {
		t.Fatalf("query failed: %v", err)
	}
}

func expectSQL(t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	var ok bool
	if err := p.QueryRow(ctx, sql, args...).Scan(&ok); err != nil || !ok {
		t.Fatalf("expectation failed (%v): %s", err, sql)
	}
}

func expectRejected(t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string) {
	t.Helper()
	_, err := p.Exec(ctx, sql)
	if !isCheckViolation(err) {
		t.Fatalf("expected check violation 23514 (%v): %s", err, sql)
	}
}

func isCheckViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514"
}

func TestIsCheckViolation(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("connection reset"), false},
		{&pgconn.PgError{Code: "23505"}, false},
		{&pgconn.PgError{Code: "23514"}, true},
		{fmt.Errorf("exec: %w", &pgconn.PgError{Code: "23514"}), true},
	}
	for i, c := range cases {
		if got := isCheckViolation(c.err); got != c.want {
			t.Errorf("case %d: got %v, want %v", i, got, c.want)
		}
	}
}
