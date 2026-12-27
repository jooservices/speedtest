//go:build integration

package db_test

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/migrations"
)

const historyOrderBaseline = int64(49)
const historyOrderCandidate = int64(50)

// historyOrderBaselineFS excludes the index migration so the legacy candidate
// reproduces the real stage journal: 49 is applied, and 48 never was.
type historyOrderBaselineFS struct{ fs.FS }

func (f historyOrderBaselineFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(f.FS, name)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
		return strings.HasSuffix(entry.Name(), "_results_history_order.sql")
	}), nil
}

func applyHistoryOrderBaseline(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	conn := stdlib.OpenDBFromPool(pool)
	defer func() { _ = conn.Close() }()
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, conn,
		historyOrderBaselineFS{migrations.Files}, goose.WithSessionLocker(locker))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, historyOrderBaseline); err != nil {
		t.Fatal(err)
	}
	expectSQL(t, ctx, pool, `SELECT NOT EXISTS (
		SELECT 1 FROM goose_db_version WHERE version_id = 48 AND is_applied)`)
}

func seedHistoryOrderRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	exec(t, ctx, pool, `INSERT INTO nodes (id, name, expected_down_mbps, expected_up_mbps)
		VALUES ('00000000-0000-4000-8000-000000000001', 'history-order-fixture', 100, 20)`)
	exec(t, ctx, pool, `INSERT INTO ip_addresses (ip) VALUES ('203.0.113.1')`)
	exec(t, ctx, pool, `INSERT INTO results (id, node_id, ts, status, down_mbps, up_mbps, ping_ms, ip, threads, server_id, server)
		VALUES ('00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000001',
		        '2026-12-18T12:00:00Z', 'ok', 100, 20, 5, '203.0.113.1', 4, 1, '{"name":"fixture"}'),
		       ('00000000-0000-4000-8000-000000000003', '00000000-0000-4000-8000-000000000001',
		        '2026-12-18T12:00:00Z', 'ok', 90, 10, 6, '203.0.113.1', 4, 1, '{"name":"fixture"}'),
		       ('00000000-0000-4000-8000-000000000004', '00000000-0000-4000-8000-000000000001',
		        '2026-12-18T11:55:00Z', 'ok', 85, 9, 7, '203.0.113.1', 4, 1, '{"name":"fixture"}')`)
}

const historyOrderRows = `SELECT jsonb_agg(to_jsonb(r) ORDER BY ts DESC NULLS LAST, id DESC)::text FROM results r`

func expectHistoryOrderState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, version int64, indexed bool, baselineRows string) {
	t.Helper()
	actual := currentMigrationVersion(t, ctx, pool)
	if indexed && actual < version {
		t.Fatalf("schema version = %d, want at least %d", actual, version)
	}
	if !indexed && actual != version {
		t.Fatalf("schema version = %d, want %d", actual, version)
	}
	if indexed {
		expectSQL(t, ctx, pool, `SELECT EXISTS (
			SELECT 1 FROM goose_db_version WHERE version_id = 50 AND is_applied)`)
		expectSQL(t, ctx, pool, `SELECT EXISTS (SELECT 1 FROM pg_index
			WHERE indexrelid = to_regclass('public.results_ts_id_idx') AND indrelid = 'public.results'::regclass
			AND indisvalid AND indisready
			AND pg_get_indexdef(indexrelid) LIKE '% USING btree (ts DESC NULLS LAST, id DESC)')`)
	} else {
		expectSQL(t, ctx, pool, `SELECT to_regclass('public.results_ts_id_idx') IS NULL`)
	}
	var actualRows string
	scanOne(t, ctx, pool, historyOrderRows, &actualRows)
	if actualRows != baselineRows {
		t.Fatal("migration changed one or more history rows")
	}
}

func TestHistoryIndexUpgradeFromStage49(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	applyHistoryOrderBaseline(t, ctx, pool)
	seedHistoryOrderRows(t, ctx, pool)
	var rows string
	scanOne(t, ctx, pool, historyOrderRows, &rows)
	expectSQL(t, ctx, pool, `SELECT array_agg(right(id::text, 1) ORDER BY ts DESC NULLS LAST, id DESC)
		= ARRAY['3','2','4'] FROM results`)
	expectHistoryOrderState(t, ctx, pool, historyOrderBaseline, false, rows)

	dbtest.MigrateUp(t, pool)
	expectHistoryOrderState(t, ctx, pool, historyOrderCandidate, true, rows)
	if err := db.MigrateDownTo(ctx, pool, historyOrderBaseline); err != nil {
		t.Fatal(err)
	}
	expectHistoryOrderState(t, ctx, pool, historyOrderBaseline, false, rows)
	dbtest.MigrateUp(t, pool)
	expectHistoryOrderState(t, ctx, pool, historyOrderCandidate, true, rows)
}
