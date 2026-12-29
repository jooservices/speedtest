//go:build integration

package db_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/migrations"
)

// TestGeoProviderLeaseUpgradeFromProduction39 proves the existing provider
// ledger survives the production upgrade path, a rollback to 49, and reapply.
func TestGeoProviderLeaseUpgradeFromProduction39(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	migrateGeoLeaseTo(t, ctx, pool, 39)
	exec(t, ctx, pool, `INSERT INTO geo_provider_usage
        (provider, day, requests, minute_requests, blocked_until)
        VALUES ('freeipapi', '2026-12-28', 7, 3, '2026-12-28T12:00:00Z')`)
	checkRow := func() {
		t.Helper()
		expectSQL(t, ctx, pool, `SELECT EXISTS (
            SELECT 1 FROM geo_provider_usage
            WHERE provider='freeipapi' AND day='2026-12-28' AND requests=7
              AND minute_requests=3 AND blocked_until='2026-12-28T12:00:00Z')`)
	}
	checkColumns := func(want bool) {
		t.Helper()
		var got int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
            WHERE table_schema='public' AND table_name='geo_provider_usage'
              AND column_name IN ('lease_token','minute_allowance')`).Scan(&got)
		wantCount := 0
		if want {
			wantCount = 2
		}
		if err != nil || got != wantCount {
			t.Fatalf("lease columns=%d, want %d: %v", got, wantCount, err)
		}
	}
	checkRow()
	checkColumns(false)
	checkNo48 := func() {
		t.Helper()
		expectSQL(t, ctx, pool, `SELECT NOT EXISTS (
            SELECT 1 FROM goose_db_version WHERE version_id=48 AND is_applied)`)
	}
	checkNo48()

	migrateGeoLeaseTo(t, ctx, pool, 50)
	if got := currentMigrationVersion(t, ctx, pool); got != 50 {
		t.Fatalf("upgrade version=%d, want 50", got)
	}
	checkRow()
	checkColumns(true)
	checkNo48()
	if err := db.MigrateDownTo(ctx, pool, 49); err != nil {
		t.Fatal(err)
	}
	if got := currentMigrationVersion(t, ctx, pool); got != 49 {
		t.Fatalf("rollback version=%d, want 49", got)
	}
	checkRow()
	checkColumns(false)
	migrateGeoLeaseTo(t, ctx, pool, 50)
	if got := currentMigrationVersion(t, ctx, pool); got != 50 {
		t.Fatalf("reapply version=%d, want 50", got)
	}
	checkRow()
	checkColumns(true)
	checkNo48()
}

func migrateGeoLeaseTo(t *testing.T, ctx context.Context, pool *pgxpool.Pool, version int64) {
	t.Helper()
	conn := stdlib.OpenDBFromPool(pool)
	defer func() { _ = conn.Close() }()
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, conn,
		migrations.Files, goose.WithSessionLocker(locker))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, version); err != nil {
		t.Fatal(err)
	}
}
