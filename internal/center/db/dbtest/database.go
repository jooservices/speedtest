//go:build integration

// Package dbtest provides destructive fixtures for serial database integration tests.
package dbtest

import (
	"context"
	"io/fs"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/migrations"
)

type testReporter interface {
	Helper()
	Fatal(...any)
	Log(...any)
}

// resetRoutine is a function created by the embedded migrations, identified by name and argument types.
// DROP TABLE removes the triggers but leaves these functions behind, so a fresh migration run would fail with 42723.
type resetRoutine struct {
	name    string
	args    string // argument types as reported by oidvectortypes, empty for no arguments
	drop    string
	failure string
}

func speedtestRoutines() []resetRoutine {
	return []resetRoutine{
		{"speedtest_record_monthly_usage", "", `DROP FUNCTION IF EXISTS speedtest_record_monthly_usage()`, "could not reset usage trigger function"},
		{"speedtest_lock_usage_budget_changes", "", `DROP FUNCTION IF EXISTS speedtest_lock_usage_budget_changes()`, "could not reset usage lifecycle lock function"},
		{"engine_schedules_stamp_valid_since", "", `DROP FUNCTION IF EXISTS public.engine_schedules_stamp_valid_since()`, "could not reset schedule evidence function"},
		{"schedules_require_primary_mirror", "", `DROP FUNCTION IF EXISTS public.schedules_require_primary_mirror()`, "could not reset schedule mirror guard function"},
		{"record_node_plan_assignment", "", `DROP FUNCTION IF EXISTS public.record_node_plan_assignment()`, "could not reset plan assignment history function"},
		{"record_isp_plan_version", "", `DROP FUNCTION IF EXISTS public.record_isp_plan_version()`, "could not reset plan version history function"},
		// Migration 46, in its down order.
		{"measurement_slot_skips_immutable", "", `DROP FUNCTION IF EXISTS public.measurement_slot_skips_immutable()`, "could not reset slot skip guard function"},
		{"measurement_slots_engines_changed", "", `DROP FUNCTION IF EXISTS public.measurement_slots_engines_changed()`, "could not reset slot engine trigger function"},
		{"measurement_slots_node_changed", "", `DROP FUNCTION IF EXISTS public.measurement_slots_node_changed()`, "could not reset slot node trigger function"},
		{"measurement_slots_sync", "uuid", `DROP FUNCTION IF EXISTS public.measurement_slots_sync(uuid)`, "could not reset slot sync function"},
		{"measurement_slot_snapshot", "uuid", `DROP FUNCTION IF EXISTS public.measurement_slot_snapshot(uuid)`, "could not reset slot snapshot function"},
		{"measurement_slot_segments_no_overlap", "", `DROP FUNCTION IF EXISTS public.measurement_slot_segments_no_overlap()`, "could not reset slot segment overlap function"},
		{"measurement_slot_segments_guard", "", `DROP FUNCTION IF EXISTS public.measurement_slot_segments_guard()`, "could not reset slot segment guard function"},
	}
}

// dropRoutines drops each known Speedtest function without CASCADE, then confirms none of those signatures remain in public.
func dropRoutines(t testReporter, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	routines := speedtestRoutines()
	sigs := make([]string, 0, len(routines))
	for _, r := range routines {
		if _, err := pool.Exec(ctx, r.drop); err != nil {
			t.Fatal(r.failure)
		}
		sigs = append(sigs, r.name+"("+r.args+")")
	}
	var left int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'public' AND p.proname || '(' || oidvectortypes(p.proargtypes) || ')' = ANY($1)`, sigs).Scan(&left)
	if err != nil || left != 0 {
		t.Fatal("test database reset left Speedtest trigger functions")
	}
}

func verify(t testReporter, _ context.Context, _ *pgxpool.Pool) {
	t.Helper()
	if err := db.CheckDestructiveAllowed(config.AppEnv()); err != nil {
		t.Fatal(err)
	}
}

// Reset removes only Speedtest tables and its migration journal, without CASCADE.
// It must never run concurrently with another suite against the same database.
func Reset(t testReporter, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	verify(t, ctx, pool)
	// The Speedtest tables are the ones the embedded migrations create (plus the goose journal), so a new migration needs no change
	// here. Tables that no migration creates are unrelated: they are never removed (the count check below then fails).
	known := speedtestTables()
	var names []string
	rows, err := pool.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'`)
	if err != nil {
		t.Fatal("could not list test database tables")
	}
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			t.Fatal("could not read test database tables")
		}
		if known[name] {
			names = append(names, "public."+name)
		}
	}
	rows.Close()
	if len(names) > 0 {
		// One statement, without CASCADE: PostgreSQL orders the foreign keys, and a dependent object outside the list stops the reset.
		if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS "+strings.Join(names, ", ")); err != nil {
			t.Fatal("could not reset test database")
		}
	}
	dropRoutines(t, ctx, pool)
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'").Scan(&count); err != nil || count != 0 {
		t.Fatal("test database reset did not leave an empty schema")
	}
	t.Log("PASS: test database reset; project tables and goose journal absent")
}

// MigrateUp verifies ownership before applying the embedded test schema.
func MigrateUp(t testReporter, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	verify(t, ctx, pool)
	if err := db.Migrate(ctx, pool, "up"); err != nil {
		t.Fatal(err)
	}
}

var createTable = regexp.MustCompile(`(?im)^\s*CREATE TABLE (?:IF NOT EXISTS )?(?:public\.)?([a-z_][a-z0-9_]*)`)

// speedtestTables lists every table the embedded migrations create, plus the goose journal.
func speedtestTables() map[string]bool {
	known := map[string]bool{"goose_db_version": true}
	files, err := fs.Glob(migrations.Files, "*.sql")
	if err != nil {
		return known
	}
	for _, name := range files {
		data, err := fs.ReadFile(migrations.Files, name)
		if err != nil {
			continue
		}
		for _, m := range createTable.FindAllStringSubmatch(string(data), -1) {
			known[m[1]] = true
		}
	}
	return known
}
