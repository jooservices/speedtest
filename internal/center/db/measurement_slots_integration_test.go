//go:build integration

package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
)

// JOOST-219 (migration 46): measurement slot segments, skip evidence, slot-tagged results, overdue episodes.
const (
	m46Version = 46

	m46InsertNode = `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,installed_engines,primary_engine)
VALUES (gen_random_uuid(),'slot fixture '||md5(random()::text),300,100,ARRAY['ookla','librespeed']::text[],'librespeed') RETURNING id::text`
	m46InsertMirror  = `INSERT INTO schedules(node_id,interval_minutes,offset_minutes,enabled,revision) VALUES ($1::uuid,30,5,true,2)`
	m46InsertEngines = `INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision)
VALUES ($1::uuid,'ookla',60,0,true,1),($1::uuid,'librespeed',30,5,true,2)`
	m46InsertResult = `INSERT INTO results(id,node_id,engine,ts,status,threads,error)
VALUES (gen_random_uuid(),$1::uuid,'librespeed',now(),'failed',4,'fixture') RETURNING id::text`
	m46SlotResult = `INSERT INTO results(id,node_id,engine,ts,status,threads,error,manual,slot_revision,slot_minute,received_at)
VALUES (gen_random_uuid(),$1::uuid,'ookla',now(),'failed',4,'fixture',$2,$3::text,$4::bigint,CASE WHEN $5::boolean THEN clock_timestamp() END)`
	m46Skip    = `INSERT INTO measurement_slot_skips(node_id,engine,revision,from_minute,through_minute) VALUES ($1::uuid,'ookla',$2,$3,$4)`
	m46Episode = `INSERT INTO measurement_slot_episodes(node_id,engine,due_minute,revision,kind) VALUES ($1::uuid,$2,$3,'1.3','late')`

	m46Count = `SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid AND engine=$2`
	// Every closed segment must end exactly where the next one of the same engine starts.
	m46Gaps = `SELECT count(*) FROM (
 SELECT effective_to, lead(effective_from) OVER (PARTITION BY engine ORDER BY effective_from) AS nxt
 FROM measurement_slot_segments WHERE node_id=$1::uuid) s
WHERE (nxt IS NOT NULL AND effective_to IS DISTINCT FROM nxt) OR (nxt IS NULL AND effective_to IS NOT NULL)`
	// Current segments are checked against the source rows directly, not via measurement_slot_snapshot.
	m46Current = `SELECT (SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid AND effective_to IS NULL)
 = (SELECT count(*) FROM engine_schedules WHERE node_id=$1::uuid)
AND (SELECT count(*) FROM engine_schedules e JOIN nodes n ON n.id=e.node_id
 JOIN measurement_slot_segments s ON s.node_id=e.node_id AND s.engine=e.engine AND s.effective_to IS NULL
 WHERE e.node_id=$1::uuid
  AND (s.schedule_revision,s.interval_minutes,s.offset_minutes,s.schedule_enabled,s.node_enabled)
   = (e.revision,e.interval_minutes,e.offset_minutes,e.enabled,n.enabled)
  AND s.config_revision = n.config_revision::text||'.'||(SELECT sum(revision) FROM engine_schedules WHERE node_id=n.id)::text)
 = (SELECT count(*) FROM engine_schedules WHERE node_id=$1::uuid)`
	m46Flags = `SELECT EXISTS(SELECT 1 FROM measurement_slot_segments WHERE node_id=$1::uuid AND engine=$2
 AND effective_to IS NULL AND schedule_enabled=$3 AND node_enabled=$4)`
	m46Confirmed = `SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid AND first_confirmed_at IS NOT NULL`
	m46NodeRows  = `SELECT (SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid)
 + (SELECT count(*) FROM measurement_slot_skips WHERE node_id=$1::uuid)
 + (SELECT count(*) FROM measurement_slot_episodes WHERE node_id=$1::uuid)`

	m46ResultCore     = `SELECT concat_ws('|',id,node_id,engine,status,error,ts) FROM results WHERE id=$1::uuid`
	m46ResultUntagged = `SELECT slot_revision IS NULL AND slot_minute IS NULL AND received_at IS NULL FROM results WHERE id=$1::uuid`
	m46DataState      = `SELECT concat_ws('|',n.name,n.enabled,n.config_revision,
 (SELECT string_agg(concat_ws(':',e.engine,e.interval_minutes,e.offset_minutes,e.enabled,e.revision,e.valid_since),',' ORDER BY e.engine)
  FROM engine_schedules e WHERE e.node_id=n.id))
FROM nodes n WHERE n.id=$1::uuid`

	// Everything migration 46 creates; must be zero after rollback.
	m46Objects = `SELECT (SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace AND relname IN
  ('measurement_slot_segments','measurement_slot_skips','measurement_slot_episodes','results_slot_idx',
   'measurement_slot_segments_current_idx','measurement_slot_episodes_open_idx'))
 + (SELECT count(*) FROM pg_proc WHERE pronamespace='public'::regnamespace AND proname IN
  ('measurement_slot_segments_guard','measurement_slot_snapshot','measurement_slots_sync','measurement_slots_node_changed',
   'measurement_slots_engines_changed','measurement_slot_skips_immutable'))
 + (SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname IN
  ('nodes_measurement_slots','engine_schedules_measurement_slots_insert','engine_schedules_measurement_slots_update',
   'engine_schedules_measurement_slots_delete','measurement_slot_segments_guard','measurement_slot_skips_immutable'))
 + (SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='results'
  AND column_name IN ('slot_revision','slot_minute','received_at'))`
	// Core objects that must exist after migrating up, whatever the final trigger/constraint layout.
	m46Core = `SELECT (SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace AND relkind='r'
  AND relname IN ('measurement_slot_segments','measurement_slot_skips','measurement_slot_episodes'))
 + (SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='results'
  AND column_name IN ('slot_revision','slot_minute','received_at'))`
)

func TestMeasurementSlotSegmentHistoryIntegration(t *testing.T) {
	pool, ctx := m46Ready(t)
	node := m46Node(t, ctx, pool)
	result := m46Scalar[string](t, ctx, pool, m46InsertResult, node)
	state := m46Scalar[string](t, ctx, pool, m46ResultCore, result)
	m46Segments(t, ctx, pool, node, 1, 1)
	if n := m46Scalar[int64](t, ctx, pool, m46Confirmed, node); n != 0 {
		t.Fatal("new segments must start unconfirmed", n)
	}

	// Writes that change nothing the agent sees must not open segments.
	m46Exec(t, ctx, pool, `UPDATE engine_schedules SET interval_minutes=interval_minutes WHERE node_id=$1::uuid`, node)
	m46Exec(t, ctx, pool, `UPDATE nodes SET name=name, enabled=enabled, config_revision=config_revision WHERE id=$1::uuid`, node)
	m46Segments(t, ctx, pool, node, 1, 1)

	// A schedule change bumps the revision sum, so every engine of the node re-segments.
	m46Exec(t, ctx, pool, `UPDATE engine_schedules SET interval_minutes=90, revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`, node)
	m46Segments(t, ctx, pool, node, 2, 2)
	if !m46Scalar[bool](t, ctx, pool, `SELECT EXISTS(SELECT 1 FROM measurement_slot_segments WHERE node_id=$1::uuid
 AND engine='ookla' AND effective_to IS NOT NULL AND (interval_minutes,schedule_revision)=(60,1))`, node) {
		t.Fatal("closed segment lost its original schedule")
	}

	// Engine pause/resume: a disabled engine keeps an explicit disabled segment.
	m46Exec(t, ctx, pool, `UPDATE engine_schedules SET enabled=false, revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`, node)
	m46Segments(t, ctx, pool, node, 3, 3)
	m46AssertFlags(t, ctx, pool, node, "ookla", false, true)
	m46AssertFlags(t, ctx, pool, node, "librespeed", true, true)
	m46Exec(t, ctx, pool, `UPDATE engine_schedules SET enabled=true, revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`, node)
	m46Segments(t, ctx, pool, node, 4, 4)
	m46AssertFlags(t, ctx, pool, node, "ookla", true, true)

	// Node pause/resume re-segments every engine through the node trigger.
	m46Exec(t, ctx, pool, `UPDATE nodes SET enabled=false WHERE id=$1::uuid`, node)
	m46Segments(t, ctx, pool, node, 5, 5)
	m46AssertFlags(t, ctx, pool, node, "ookla", true, false)
	m46AssertFlags(t, ctx, pool, node, "librespeed", true, false)
	m46Exec(t, ctx, pool, `UPDATE nodes SET enabled=true WHERE id=$1::uuid`, node)
	m46Segments(t, ctx, pool, node, 6, 6)

	if m46Scalar[string](t, ctx, pool, m46ResultCore, result) != state || !m46Scalar[bool](t, ctx, pool, m46ResultUntagged, result) {
		t.Fatal("existing result was mutated by segment sync")
	}
}

func TestMeasurementSlotSegmentsContiguousInTransactionIntegration(t *testing.T) {
	pool, ctx := m46Ready(t)
	node := m46Node(t, ctx, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{
		`UPDATE engine_schedules SET interval_minutes=120, revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`,
		`UPDATE engine_schedules SET offset_minutes=10, revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`,
		`UPDATE nodes SET enabled=false WHERE id=$1::uuid`,
		// Touches both engine rows in one statement: exactly one new snapshot per engine.
		`UPDATE engine_schedules SET revision=revision+(engine='ookla')::int WHERE node_id=$1::uuid`,
	} {
		if _, err := tx.Exec(ctx, q, node); err != nil {
			t.Fatalf("in-transaction change failed: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	m46Segments(t, ctx, pool, node, 5, 5)
}

func TestMeasurementSlotSegmentGuardIntegration(t *testing.T) {
	pool, ctx := m46Ready(t)
	node := m46Node(t, ctx, pool)
	change := `UPDATE engine_schedules SET revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`
	confirm := `UPDATE measurement_slot_segments SET first_confirmed_at=clock_timestamp()
 WHERE node_id=$1::uuid AND engine='ookla' AND effective_to IS NULL`
	m46Exec(t, ctx, pool, change, node)

	m46Reject(t, ctx, pool, "23000", `UPDATE measurement_slot_segments SET interval_minutes=120 WHERE node_id=$1::uuid AND effective_to IS NOT NULL`, node)
	m46Reject(t, ctx, pool, "", `UPDATE measurement_slot_segments SET effective_to=effective_to+interval '1 second'
 WHERE node_id=$1::uuid AND engine='ookla' AND effective_to IS NOT NULL`, node)
	m46Reject(t, ctx, pool, "23000", `UPDATE measurement_slot_segments SET first_confirmed_at=effective_from
 WHERE node_id=$1::uuid AND effective_to IS NOT NULL`, node)
	if n := m46Exec(t, ctx, pool, confirm, node); n != 1 {
		t.Fatal("first confirmation of the current segment rejected", n)
	}
	m46Reject(t, ctx, pool, "23000", confirm, node)

	// Closing a confirmed segment keeps its confirmation inside the range; the successor starts unconfirmed.
	m46Exec(t, ctx, pool, change, node)
	m46Segments(t, ctx, pool, node, 3, 3)
	if !m46Scalar[bool](t, ctx, pool, `SELECT count(*)=1 AND bool_and(effective_to > first_confirmed_at)
 FROM measurement_slot_segments WHERE node_id=$1::uuid AND first_confirmed_at IS NOT NULL`, node) {
		t.Fatal("confirmation not preserved on the closed segment")
	}

	// Overlapping history is rejected, whichever mechanism enforces it.
	m46Reject(t, ctx, pool, "", `INSERT INTO measurement_slot_segments(node_id,engine,schedule_revision,config_revision,interval_minutes,
 offset_minutes,schedule_enabled,node_enabled,quiet_start,quiet_end,timezone,effective_from,effective_to)
SELECT node_id,engine,schedule_revision,config_revision,interval_minutes,offset_minutes,schedule_enabled,node_enabled,
 quiet_start,quiet_end,timezone,effective_from-interval '1 hour',effective_from+interval '1 microsecond'
FROM measurement_slot_segments WHERE node_id=$1::uuid AND engine='ookla' AND effective_to IS NULL`, node)
	m46Segments(t, ctx, pool, node, 3, 3)
}

func TestMeasurementSlotEvidenceIntegration(t *testing.T) {
	pool, ctx := m46Ready(t)
	node := m46Node(t, ctx, pool)

	// Skips: replay is idempotent, rows are immutable, ranges and revisions are bounded.
	if n := m46Exec(t, ctx, pool, m46Skip+` ON CONFLICT DO NOTHING`, node, "1.3", 100, 105); n != 1 {
		t.Fatal("skip not stored", n)
	}
	if n := m46Exec(t, ctx, pool, m46Skip+` ON CONFLICT DO NOTHING`, node, "1.3", 100, 105); n != 0 {
		t.Fatal("replayed skip duplicated", n)
	}
	m46Reject(t, ctx, pool, "23505", m46Skip, node, "1.3", 100, 105)
	m46Reject(t, ctx, pool, "23000", `UPDATE measurement_slot_skips SET through_minute=through_minute WHERE node_id=$1::uuid`, node)
	m46Reject(t, ctx, pool, "23514", m46Skip, node, "1.3", 106, 105)
	m46Reject(t, ctx, pool, "23514", m46Skip, node, "01.3", 100, 105)
	m46Reject(t, ctx, pool, "23514", m46Skip, node, "1.3", 0, 5)
	if n := m46Scalar[int64](t, ctx, pool, `SELECT count(*) FROM measurement_slot_skips WHERE node_id=$1::uuid`, node); n != 1 {
		t.Fatal("unexpected skip rows", n)
	}

	// Slot-tagged results: retries may claim the same slot; tagging rules are enforced.
	m46Exec(t, ctx, pool, m46SlotResult, node, false, "1.3", 100, true)
	m46Exec(t, ctx, pool, m46SlotResult, node, false, "1.3", 100, true)
	m46Reject(t, ctx, pool, "23514", m46SlotResult, node, false, nil, 100, true)
	m46Reject(t, ctx, pool, "23514", m46SlotResult, node, false, "1.3", 100, false)
	m46Reject(t, ctx, pool, "23514", m46SlotResult, node, true, "1.3", 100, true)
	m46Reject(t, ctx, pool, "23514", m46SlotResult, node, false, "1.3", 0, true)

	// Episodes: kind is required, exact replay is a no-op and only one episode per node+engine is open.
	m46Reject(t, ctx, pool, "23514", `INSERT INTO measurement_slot_episodes(node_id,engine,due_minute,revision,kind)
 VALUES ($1::uuid,'ookla',100,'1.3','overdue')`, node)
	m46Exec(t, ctx, pool, m46Episode, node, "ookla", 100)
	if n := m46Exec(t, ctx, pool, m46Episode+` ON CONFLICT DO NOTHING`, node, "ookla", 100); n != 0 {
		t.Fatal("replayed episode duplicated", n)
	}
	m46Reject(t, ctx, pool, "23505", m46Episode, node, "ookla", 200)
	m46Exec(t, ctx, pool, m46Episode, node, "librespeed", 100)
	// Alert stamping columns start NULL and are filled later by the alerting layer.
	if n := m46Exec(t, ctx, pool, `UPDATE measurement_slot_episodes SET alert_event_id=gen_random_uuid(), notified_channels=ARRAY['webhook']
 WHERE node_id=$1::uuid AND engine='ookla'`, node); n != 1 {
		t.Fatal("alert stamp not stored", n)
	}

	// Closure: closed_at iff closed_reason, recovery_result_id iff the reason is recovered.
	for _, set := range []string{
		`closed_at=opened_at-interval '1 second', closed_reason='excused'`,
		`closed_at=clock_timestamp()`,
		`closed_reason='excused'`,
		`closed_at=clock_timestamp(), closed_reason='expired'`,
		`closed_at=clock_timestamp(), closed_reason='recovered'`,
		`recovery_result_id=gen_random_uuid()`,
		`closed_at=clock_timestamp(), closed_reason='excused', recovery_result_id=gen_random_uuid()`,
	} {
		m46Reject(t, ctx, pool, "23514", `UPDATE measurement_slot_episodes SET `+set+` WHERE node_id=$1::uuid AND engine='ookla'`, node)
	}
	// No FK on recovery_result_id: a retained-away result id is still accepted.
	if n := m46Exec(t, ctx, pool, `UPDATE measurement_slot_episodes SET closed_at=clock_timestamp(), closed_reason='recovered',
 recovery_result_id=gen_random_uuid() WHERE node_id=$1::uuid AND engine='ookla' AND closed_at IS NULL`, node); n != 1 {
		t.Fatal("episode not recovered", n)
	}
	// A closed episode keeps its key: exact replay stays rejected.
	m46Reject(t, ctx, pool, "23505", m46Episode, node, "ookla", 100)
	if n := m46Exec(t, ctx, pool, m46Episode+` ON CONFLICT DO NOTHING`, node, "ookla", 100); n != 0 {
		t.Fatal("replayed closed episode reopened", n)
	}

	closeEpisode := `UPDATE measurement_slot_episodes SET closed_at=clock_timestamp(), closed_reason=$2
 WHERE node_id=$1::uuid AND engine=$3 AND closed_at IS NULL`
	m46Exec(t, ctx, pool, m46Episode, node, "ookla", 200)
	if n := m46Exec(t, ctx, pool, closeEpisode, node, "excused", "ookla"); n != 1 {
		t.Fatal("episode not excused", n)
	}
	if n := m46Exec(t, ctx, pool, closeEpisode, node, "suppressed", "librespeed"); n != 1 {
		t.Fatal("episode not suppressed", n)
	}
	m46Exec(t, ctx, pool, m46Episode, node, "ookla", 300)
	if !m46Scalar[bool](t, ctx, pool, `SELECT string_agg(engine||':'||due_minute||':'||coalesce(closed_reason,'open'), ',' ORDER BY engine, due_minute)
 = 'librespeed:100:suppressed,ookla:100:recovered,ookla:200:excused,ookla:300:open'
 FROM measurement_slot_episodes WHERE node_id=$1::uuid`, node) {
		t.Fatal("unexpected episode history")
	}
}

func TestMeasurementSlotNodeCascadeIntegration(t *testing.T) {
	pool, ctx := m46Ready(t)
	keep, gone := m46Node(t, ctx, pool), m46Node(t, ctx, pool)
	for _, node := range []string{keep, gone} {
		m46Exec(t, ctx, pool, `UPDATE engine_schedules SET revision=revision+1 WHERE node_id=$1::uuid AND engine='ookla'`, node)
		m46Exec(t, ctx, pool, m46Skip, node, "1.3", 100, 105)
		m46Exec(t, ctx, pool, m46Episode, node, "ookla", 100)
	}
	m46Exec(t, ctx, pool, `DELETE FROM nodes WHERE id=$1::uuid`, gone)
	if n := m46Scalar[int64](t, ctx, pool, m46NodeRows, gone); n != 0 {
		t.Fatal("slot rows survived node deletion", n)
	}
	if n := m46Scalar[int64](t, ctx, pool, m46NodeRows, keep); n != 6 {
		t.Fatal("other node's slot rows changed", n)
	}
	m46Segments(t, ctx, pool, keep, 2, 2)
}

func TestMeasurementSlotMigrationRollbackIntegration(t *testing.T) {
	pool, ctx := m46Ready(t)
	m46DownBefore(t, ctx, pool)
	node := m46Node(t, ctx, pool)
	result := m46Scalar[string](t, ctx, pool, m46InsertResult, node)
	data := m46Scalar[string](t, ctx, pool, m46DataState, node)
	res := m46Scalar[string](t, ctx, pool, m46ResultCore, result)

	for round := 0; round < 2; round++ {
		dbtest.MigrateUp(t, pool)
		if v := currentMigrationVersion(t, ctx, pool); v < m46Version {
			t.Fatal("migration 46 not reapplied", v)
		}
		if n := m46Scalar[int64](t, ctx, pool, m46Core); n != 6 {
			t.Fatal("migration 46 objects missing", n)
		}
		// Backfill: one current, unconfirmed segment per engine; no rewrite of nodes, schedules or results.
		m46Segments(t, ctx, pool, node, 1, 1)
		if n := m46Scalar[int64](t, ctx, pool, m46Confirmed, node); n != 0 {
			t.Fatal("backfilled segments must be unconfirmed", n)
		}
		m46AssertData(t, ctx, pool, node, result, data, res)
		if !m46Scalar[bool](t, ctx, pool, m46ResultUntagged, result) {
			t.Fatal("existing result received a guessed slot")
		}
		m46DownBefore(t, ctx, pool)
		m46AssertData(t, ctx, pool, node, result, data, res)
	}
	dbtest.MigrateUp(t, pool)
	if n := m46Scalar[int64](t, ctx, pool, m46Core); n != 6 {
		t.Fatal("schema not restored after rollback", n)
	}
}

func m46Ready(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	pool, ctx := testPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	if v := currentMigrationVersion(t, ctx, pool); v < m46Version {
		t.Fatal("migration 46 not applied", v)
	}
	return pool, ctx
}

// m46DownBefore rolls back through 46 and any later migrations. It lands on 45, or on 44 when 45 is absent.
func m46DownBefore(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	for currentMigrationVersion(t, ctx, p) >= m46Version {
		if err := db.Migrate(ctx, p, "down"); err != nil {
			t.Fatal(err)
		}
	}
	if v := currentMigrationVersion(t, ctx, p); v < m46Version-2 {
		t.Fatal("rolled back past migration 44", v)
	}
	if n := m46Scalar[int64](t, ctx, p, m46Objects); n != 0 {
		t.Fatal("migration 46 objects left after rollback", n)
	}
}

func m46Node(t *testing.T, ctx context.Context, p *pgxpool.Pool) string {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	if err := tx.QueryRow(ctx, m46InsertNode).Scan(&id); err != nil {
		t.Fatalf("insert node: %v", err)
	}
	for _, q := range []string{m46InsertMirror, m46InsertEngines} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			t.Fatalf("fixture failed: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

func m46Segments(t *testing.T, ctx context.Context, p *pgxpool.Pool, node string, ookla, librespeed int64) {
	t.Helper()
	for engine, want := range map[string]int64{"ookla": ookla, "librespeed": librespeed} {
		if got := m46Scalar[int64](t, ctx, p, m46Count, node, engine); got != want {
			t.Fatalf("%s segments = %d, want %d", engine, got, want)
		}
	}
	if gaps := m46Scalar[int64](t, ctx, p, m46Gaps, node); gaps != 0 {
		t.Fatalf("%d non-contiguous segment boundaries", gaps)
	}
	if !m46Scalar[bool](t, ctx, p, m46Current, node) {
		t.Fatal("current segments do not match engine schedules and node state")
	}
}

func m46AssertFlags(t *testing.T, ctx context.Context, p *pgxpool.Pool, node, engine string, schedule, nodeEnabled bool) {
	t.Helper()
	if !m46Scalar[bool](t, ctx, p, m46Flags, node, engine, schedule, nodeEnabled) {
		t.Fatalf("%s current segment flags != (%v,%v)", engine, schedule, nodeEnabled)
	}
}

func m46AssertData(t *testing.T, ctx context.Context, p *pgxpool.Pool, node, result, data, res string) {
	t.Helper()
	if m46Scalar[string](t, ctx, p, m46DataState, node) != data {
		t.Fatal("node or engine schedule data changed")
	}
	if m46Scalar[string](t, ctx, p, m46ResultCore, result) != res {
		t.Fatal("result data changed")
	}
}

func m46Scalar[T any](t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := p.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
		t.Fatalf("query failed: %v", err)
	}
	return v
}

func m46Exec(t *testing.T, ctx context.Context, p *pgxpool.Pool, sql string, args ...any) int64 {
	t.Helper()
	tag, err := p.Exec(ctx, sql, args...)
	if err != nil {
		t.Fatalf("exec failed: %v", err)
	}
	return tag.RowsAffected()
}

// m46Reject expects the statement to fail; an empty code accepts any database error.
func m46Reject(t *testing.T, ctx context.Context, p *pgxpool.Pool, code, sql string, args ...any) {
	t.Helper()
	_, err := p.Exec(ctx, sql, args...)
	var pg *pgconn.PgError
	if err == nil || (code != "" && (!errors.As(err, &pg) || pg.Code != code)) {
		t.Fatalf("expected rejection %q, got %v", code, err)
	}
}
