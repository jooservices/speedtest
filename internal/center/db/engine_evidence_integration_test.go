//go:build integration

package db_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
)

const (
	m41Fixture = `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,installed_engines,primary_engine) VALUES ('00000000-0000-4000-8000-000000004101','evidence fixture',300,100,ARRAY['ookla','librespeed']::text[],'librespeed');
INSERT INTO schedules(node_id,interval_minutes,offset_minutes,enabled,revision) VALUES ('00000000-0000-4000-8000-000000004101',30,5,true,2);
INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision) VALUES ('00000000-0000-4000-8000-000000004101','ookla',60,0,true,1),('00000000-0000-4000-8000-000000004101','librespeed',30,5,true,2);
INSERT INTO results(id,node_id,engine,ts,status,threads,error) VALUES ('00000000-0000-4000-8000-000000004102','00000000-0000-4000-8000-000000004101','librespeed',now(),'failed',4,'fixture');`
	m41UnknownEvidence = `SELECT count(*) FROM engine_schedules WHERE node_id='00000000-0000-4000-8000-000000004101' AND valid_since IS NULL`
	m41Objects         = `SELECT (SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname IN ('engine_schedules_valid_since','schedules_primary_mirror_guard'))
 + (SELECT count(*) FROM pg_proc WHERE proname IN ('engine_schedules_stamp_valid_since','schedules_require_primary_mirror'))
 + (SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='engine_schedules' AND column_name='valid_since')`
	m41Data = `SELECT EXISTS(SELECT 1 FROM nodes WHERE id='00000000-0000-4000-8000-000000004101' AND primary_engine=$1)
 AND (SELECT count(*) FROM engine_schedules WHERE node_id='00000000-0000-4000-8000-000000004101'
  AND (engine,interval_minutes,offset_minutes,enabled,revision) IN (('ookla',60,0,true,1),('librespeed',30,5,true,2)))=2
 AND EXISTS(SELECT 1 FROM results WHERE id='00000000-0000-4000-8000-000000004102' AND engine='librespeed')
 AND EXISTS(SELECT 1 FROM schedules WHERE node_id='00000000-0000-4000-8000-000000004101' AND (interval_minutes,offset_minutes,enabled)=(30,5,true))`
	m41SetPrimary   = `UPDATE nodes SET primary_engine=$1 WHERE id='00000000-0000-4000-8000-000000004101'`
	m41DeleteMirror = `DELETE FROM schedules WHERE node_id='00000000-0000-4000-8000-000000004101'`
	m41Mirror       = `SELECT EXISTS(SELECT 1 FROM schedules WHERE node_id='00000000-0000-4000-8000-000000004101' AND interval_minutes=$1 AND offset_minutes=$2 AND enabled AND revision=$3)`
)

func TestEngineEvidenceMigrationRollbackIntegration(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	m41DownTo(t, ctx, pool, 40)
	m41AssertVersion(t, ctx, pool, 40)
	exec(t, ctx, pool, m41Fixture)
	dbtest.MigrateUp(t, pool)
	m41AssertUnknownEvidence(t, ctx, pool)

	m41DownTo(t, ctx, pool, 41)
	if err := db.Migrate(ctx, pool, "down"); err == nil {
		t.Fatal("migration 41 rollback succeeded with a librespeed primary")
	}
	m41AssertVersion(t, ctx, pool, 41)
	m41AssertState(t, ctx, pool, 5, "librespeed")
	m41AssertUnknownEvidence(t, ctx, pool)

	m41SetPrimaryEngine(t, ctx, pool, "ookla")
	if err := db.Migrate(ctx, pool, "down"); err != nil {
		t.Fatal(err)
	}
	m41AssertVersion(t, ctx, pool, 40)
	m41AssertState(t, ctx, pool, 0, "ookla")

	dbtest.MigrateUp(t, pool)
	if v := currentMigrationVersion(t, ctx, pool); v < 41 {
		t.Fatal("migration 41 not reapplied", v)
	}
	m41AssertState(t, ctx, pool, 5, "ookla")
	m41AssertUnknownEvidence(t, ctx, pool)
	m41SetPrimaryEngine(t, ctx, pool, "librespeed")
	if _, err := pool.Exec(ctx, `UPDATE schedules SET interval_minutes=45 WHERE node_id='00000000-0000-4000-8000-000000004101'`); err == nil {
		t.Fatal("reinstalled guard accepted a non-primary schedule mirror")
	}
	t.Log("PASS: rollback blocked with librespeed primary; ookla primary rolls back to 40 and up again; evidence stays unknown; guard reinstalled; data preserved")
}

func TestEngineEvidenceMigrationMirrorRepairIntegration(t *testing.T) {
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	m41DownTo(t, ctx, pool, 40)
	m41AssertVersion(t, ctx, pool, 40)
	exec(t, ctx, pool, m41Fixture)
	exec(t, ctx, pool, m41DeleteMirror)
	dbtest.MigrateUp(t, pool)
	m41AssertMirror(t, ctx, pool, 30, 5, 2)

	m41DownTo(t, ctx, pool, 41)
	m41SetPrimaryEngine(t, ctx, pool, "ookla")
	exec(t, ctx, pool, m41DeleteMirror)
	if err := db.Migrate(ctx, pool, "down"); err != nil {
		t.Fatal(err)
	}
	m41AssertVersion(t, ctx, pool, 40)
	m41AssertMirror(t, ctx, pool, 60, 0, 1)
}

func m41AssertMirror(t *testing.T, ctx context.Context, p *pgxpool.Pool, interval, offset, revision int) {
	t.Helper()
	var ok bool
	if err := p.QueryRow(ctx, m41Mirror, interval, offset, revision).Scan(&ok); err != nil || !ok {
		t.Fatal("schedule mirror not repaired from primary engine schedule", err, interval, offset, revision)
	}
}

func m41DownTo(t *testing.T, ctx context.Context, p *pgxpool.Pool, target int64) {
	t.Helper()
	for currentMigrationVersion(t, ctx, p) > target {
		if err := db.Migrate(ctx, p, "down"); err != nil {
			t.Fatal(err)
		}
	}
}

func m41Int(t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string) int {
	t.Helper()
	var n int
	if err := p.QueryRow(ctx, sql).Scan(&n); err != nil {
		t.Fatalf("query failed: %v", err)
	}
	return n
}

func m41SetPrimaryEngine(t *testing.T, ctx context.Context, p *pgxpool.Pool, engine string) {
	t.Helper()
	if _, err := p.Exec(ctx, m41SetPrimary, engine); err != nil {
		t.Fatalf("set primary failed: %v", err)
	}
}

func m41AssertVersion(t *testing.T, ctx context.Context, p *pgxpool.Pool, want int64) {
	t.Helper()
	if v := currentMigrationVersion(t, ctx, p); v != want {
		t.Fatal("unexpected migration version", v, want)
	}
}

func m41AssertUnknownEvidence(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	if n := m41Int(t, ctx, p, m41UnknownEvidence); n != 2 {
		t.Fatal("historical engine rows must keep unknown valid_since", n)
	}
}

func m41AssertState(t *testing.T, ctx context.Context, p *pgxpool.Pool, objects int, primary string) {
	t.Helper()
	if n := m41Int(t, ctx, p, m41Objects); n != objects {
		t.Fatal("unexpected migration 41 objects", n, objects)
	}
	var ok bool
	if err := p.QueryRow(ctx, m41Data, primary).Scan(&ok); err != nil || !ok {
		t.Fatal("fixture data not preserved", err)
	}
}
