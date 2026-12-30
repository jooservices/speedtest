//go:build integration

package db_test

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/migrations"
)

const historyOrderBaseline = int64(50)
const historyOrderCandidate = int64(51)

// historyOrderBaselineFS excludes the index migration so the legacy candidate
// reproduces the preceding schema: 50 is applied, and 48 never was.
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
	migrateHistoryOrderTo(t, ctx, pool, historyOrderBaselineFS{migrations.Files}, historyOrderBaseline)
	expectSQL(t, ctx, pool, `SELECT NOT EXISTS (
		SELECT 1 FROM goose_db_version WHERE version_id = 48 AND is_applied)`)
}

func migrateHistoryOrderTo(t *testing.T, ctx context.Context, pool *pgxpool.Pool, source fs.FS, version int64) {
	t.Helper()
	conn := stdlib.OpenDBFromPool(pool)
	defer func() { _ = conn.Close() }()
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, conn,
		source, goose.WithSessionLocker(locker))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, version); err != nil {
		t.Fatal(err)
	}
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
const historyOrderMeasurements = `SELECT jsonb_agg(jsonb_build_object(
	'id', r.id, 'node_id', r.node_id, 'ts', r.ts, 'status', r.status,
	'down_mbps', r.down_mbps, 'up_mbps', r.up_mbps, 'ping_ms', r.ping_ms,
	'ip', r.ip, 'threads', r.threads, 'server_id', r.server_id, 'server', r.server
) ORDER BY r.ts DESC NULLS LAST, r.id DESC)::text FROM results r`

func expectHistoryOrderIndexState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, version int64, indexed bool) {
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
			SELECT 1 FROM goose_db_version WHERE version_id = 51 AND is_applied)`)
		expectValidHistoryOrderIndex(t, ctx, pool)
	} else {
		expectSQL(t, ctx, pool, `SELECT to_regclass('public.results_ts_id_idx') IS NULL`)
	}
}

func expectValidHistoryOrderIndex(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	expectSQL(t, ctx, pool, `SELECT EXISTS (SELECT 1 FROM pg_index
		WHERE indexrelid = to_regclass('public.results_ts_id_idx') AND indrelid = 'public.results'::regclass
		AND indisvalid AND indisready AND indislive AND NOT indisunique
		AND pg_get_indexdef(indexrelid) LIKE '% USING btree (ts DESC NULLS LAST, id DESC)')`)
}

func expectHistoryOrderState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, version int64, indexed bool, baselineRows string) {
	t.Helper()
	expectHistoryOrderIndexState(t, ctx, pool, version, indexed)
	var actualRows string
	scanOne(t, ctx, pool, historyOrderRows, &actualRows)
	if actualRows != baselineRows {
		t.Fatal("migration changed one or more history rows")
	}
}

func TestHistoryIndexUpgradeFromStage50(t *testing.T) {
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

// Cancel the concurrent build while it waits for a pre-existing writer.
func interruptHistoryIndexBuild(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	if _, err := writer.Exec(ctx, `LOCK TABLE public.results IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	build, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer build.Release()
	if _, err := build.Exec(ctx, `SET statement_timeout = '1s'`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, resetErr := build.Exec(ctx, `RESET statement_timeout`); resetErr != nil {
			t.Error(resetErr)
		}
	}()
	_, err = build.Exec(ctx, `CREATE INDEX CONCURRENTLY results_ts_id_idx ON public.results (ts DESC NULLS LAST, id DESC)`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("concurrent build error = %v, want statement timeout", err)
	}
}

func TestHistoryIndexRejectsConflictingObjects(t *testing.T) {
	pool, ctx := testPool(t)
	tests := []struct {
		name, relation, fixture string
	}{
		{"retry index on another table", "results_ts_id_idx_retry",
			`CREATE TABLE public.history_order_unrelated (ts timestamptz, id uuid);
			 CREATE INDEX results_ts_id_idx_retry ON public.history_order_unrelated (ts DESC NULLS LAST, id DESC)`},
		{"retry index with wrong definition", "results_ts_id_idx_retry",
			`CREATE INDEX results_ts_id_idx_retry ON public.results (id)`},
		{"retry name is a table", "results_ts_id_idx_retry",
			`CREATE TABLE public.results_ts_id_idx_retry (value int)`},
		{"canonical index with wrong definition", "results_ts_id_idx",
			`CREATE INDEX results_ts_id_idx ON public.results (id)`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbtest.Reset(t, pool)
			t.Cleanup(func() {
				if tt.name == "retry index on another table" {
					exec(t, ctx, pool, `DROP TABLE public.history_order_unrelated`)
				}
				if tt.name == "retry name is a table" {
					exec(t, ctx, pool, `DROP TABLE public.results_ts_id_idx_retry`)
				}
				dbtest.Reset(t, pool)
			})
			applyHistoryOrderBaseline(t, ctx, pool)
			exec(t, ctx, pool, tt.fixture)
			var before, after uint32
			if err := pool.QueryRow(ctx, `SELECT to_regclass($1)::oid`, "public."+tt.relation).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := db.Migrate(ctx, pool, "up"); err == nil {
				t.Fatal("upgrade succeeded with a conflicting object")
			}
			if err := pool.QueryRow(ctx, `SELECT to_regclass($1)::oid`, "public."+tt.relation).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if before != after || currentMigrationVersion(t, ctx, pool) != historyOrderBaseline {
				t.Fatal("upgrade changed the conflicting object or migration version")
			}
		})
	}
}

func TestHistoryIndexRecoversExactRetryIndex(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	applyHistoryOrderBaseline(t, ctx, pool)
	exec(t, ctx, pool, `CREATE INDEX results_ts_id_idx_retry ON public.results (ts DESC NULLS LAST, id DESC)`)

	dbtest.MigrateUp(t, pool)
	expectHistoryOrderIndexState(t, ctx, pool, historyOrderCandidate, true)
	expectSQL(t, ctx, pool, `SELECT to_regclass('public.results_ts_id_idx_retry') IS NULL`)
}

func TestHistoryIndexDownRejectsConflictingIndex(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() {
		exec(t, ctx, pool, `DROP TABLE IF EXISTS public.history_order_unrelated`)
		dbtest.Reset(t, pool)
	})
	applyHistoryOrderBaseline(t, ctx, pool)
	dbtest.MigrateUp(t, pool)
	exec(t, ctx, pool, `DROP INDEX public.results_ts_id_idx`)
	exec(t, ctx, pool, `CREATE TABLE public.history_order_unrelated (ts timestamptz, id uuid);
		CREATE INDEX results_ts_id_idx ON public.history_order_unrelated (ts DESC NULLS LAST, id DESC)`)
	if err := db.MigrateDownTo(ctx, pool, historyOrderBaseline); err == nil {
		t.Fatal("rollback succeeded with a conflicting object")
	}
	expectSQL(t, ctx, pool, `SELECT EXISTS (SELECT 1 FROM pg_index
		WHERE indexrelid = to_regclass('public.results_ts_id_idx') AND indrelid = 'public.history_order_unrelated'::regclass)`)
	if got := currentMigrationVersion(t, ctx, pool); got != historyOrderCandidate {
		t.Fatalf("journal changed to %d after rejected rollback", got)
	}
}

func TestHistoryIndexRetriesInterruptedMigration(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	applyHistoryOrderBaseline(t, ctx, pool)
	seedHistoryOrderRows(t, ctx, pool)
	var rows string
	scanOne(t, ctx, pool, historyOrderRows, &rows)

	interruptHistoryIndexBuild(t, ctx, pool)
	expectSQL(t, ctx, pool, `SELECT EXISTS (SELECT 1 FROM pg_index
		WHERE indexrelid = to_regclass('public.results_ts_id_idx') AND NOT indisvalid
		AND pg_get_indexdef(indexrelid) LIKE '% USING btree (ts DESC NULLS LAST, id DESC)')`)

	// Reject only the journal write. The retry must rebuild the invalid index
	// successfully before it reaches this injected failure.
	exec(t, ctx, pool, `ALTER TABLE goose_db_version ADD CONSTRAINT interrupt_history_upgrade CHECK (version_id <> 51)`)
	if err := db.Migrate(ctx, pool, "up"); err == nil {
		t.Fatal("upgrade unexpectedly succeeded with the journal write blocked")
	}
	if got := currentMigrationVersion(t, ctx, pool); got != historyOrderBaseline {
		t.Fatalf("journal advanced to %d after failed write, want %d", got, historyOrderBaseline)
	}
	expectValidHistoryOrderIndex(t, ctx, pool)
	var indexOID string
	scanOne(t, ctx, pool, `SELECT to_regclass('public.results_ts_id_idx')::oid::text`, &indexOID)
	exec(t, ctx, pool, `ALTER TABLE goose_db_version DROP CONSTRAINT interrupt_history_upgrade`)

	// The valid index now exists without a matching journal entry.
	dbtest.MigrateUp(t, pool)
	expectHistoryOrderState(t, ctx, pool, historyOrderCandidate, true, rows)
	var recoveredOID string
	scanOne(t, ctx, pool, `SELECT to_regclass('public.results_ts_id_idx')::oid::text`, &recoveredOID)
	if recoveredOID != indexOID {
		t.Fatal("upgrade retry replaced a healthy index")
	}
	expectSQL(t, ctx, pool, `SELECT to_regclass('public.results_ts_id_idx_retry') IS NULL`)

	// Drop the index before rolling back to reproduce a drop committed before
	// Goose could delete the version record.
	exec(t, ctx, pool, `DROP INDEX CONCURRENTLY results_ts_id_idx`)
	if err := db.MigrateDownTo(ctx, pool, historyOrderBaseline); err != nil {
		t.Fatal(err)
	}
	expectHistoryOrderState(t, ctx, pool, historyOrderBaseline, false, rows)
}

// A production deployment can begin at 39. Exercise that upgrade path through 51,
// then the reversible concurrent index step back to 50 and forward again.
func TestHistoryIndexUpgradeFromProduction39(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	migrateHistoryOrderTo(t, ctx, pool, migrations.Files, 39)
	seedHistoryOrderRows(t, ctx, pool)
	var rows string
	scanOne(t, ctx, pool, historyOrderMeasurements, &rows)
	check := func(version int64, indexed bool) {
		t.Helper()
		expectHistoryOrderIndexState(t, ctx, pool, version, indexed)
		var actual string
		scanOne(t, ctx, pool, historyOrderMeasurements, &actual)
		if actual != rows {
			t.Fatal("migration changed historical measurement identities or values")
		}
	}
	check(39, false)
	dbtest.MigrateUp(t, pool)
	check(historyOrderCandidate, true)
	if err := db.MigrateDownTo(ctx, pool, historyOrderBaseline); err != nil {
		t.Fatal(err)
	}
	check(historyOrderBaseline, false)
	dbtest.MigrateUp(t, pool)
	check(historyOrderCandidate, true)
}
