//go:build integration

package ownerapi

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/db"
)

const joost194AdoptionDetail = "joost194 adoption detail must not leak"

// engineDefaultPool returns the fixture's concrete pool; registered cleanups run before openPool's pool.Close.
func engineDefaultPool(t *testing.T, f *engineDefaultFixture) *pgxpool.Pool {
	t.Helper()
	pool, ok := f.agent.Pool.(*pgxpool.Pool)
	if !ok {
		t.Fatalf("agent pool is %T, want *pgxpool.Pool", f.agent.Pool)
	}
	return pool
}

// downgradeAndReapply drops to migration 44, checks the marker column is gone, then reapplies migrations twice.
func downgradeAndReapply(t *testing.T, f *engineDefaultFixture, pool *pgxpool.Pool) {
	t.Helper()
	if err := db.MigrateDownTo(f.ctx, pool, 44); err != nil {
		t.Fatalf("migrate down to 44: %v", err)
	}
	var columns int
	if err := pool.QueryRow(f.ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema='public' AND table_name='nodes' AND column_name='pending_default_engine'`).Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("pending_default_engine after downgrade: columns=%d err=%v", columns, err)
	}
	for range 2 {
		if err := db.Migrate(f.ctx, pool, "up"); err != nil {
			t.Fatalf("reapply migrations: %v", err)
		}
	}
	pool.Reset() // drop cached statement plans built against the pre-downgrade nodes table
}

// installAdoptionFailTrigger makes librespeed adoption inserts for id fail; the returned drop is idempotent and is registered as cleanup before install.
func installAdoptionFailTrigger(t *testing.T, f *engineDefaultFixture, id string) func() {
	t.Helper()
	pool := engineDefaultPool(t, f)
	var existing int
	if err := f.agent.Pool.QueryRow(f.ctx, `SELECT count(*) FROM engine_schedules WHERE node_id=$1 AND engine='librespeed'`, id).Scan(&existing); err != nil || existing != 0 {
		t.Fatalf("precondition: adoption must insert the librespeed row (existing=%d err=%v)", existing, err)
	}
	dropTrigger := func() {
		for _, stmt := range []string{`DROP TRIGGER IF EXISTS joost194_fail_adopt ON engine_schedules`, `DROP FUNCTION IF EXISTS joost194_fail_adopt()`} {
			if _, err := pool.Exec(context.Background(), stmt); err != nil {
				t.Errorf("drop adoption trigger: %v", err)
			}
		}
	}
	t.Cleanup(dropTrigger)
	for _, stmt := range []string{
		`CREATE FUNCTION joost194_fail_adopt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.node_id::text = TG_ARGV[0] AND NEW.engine = 'librespeed' THEN RAISE EXCEPTION '` + joost194AdoptionDetail + `'; END IF; RETURN NEW; END $$`,
		`CREATE TRIGGER joost194_fail_adopt AFTER INSERT ON engine_schedules FOR EACH ROW EXECUTE FUNCTION joost194_fail_adopt('` + strings.ReplaceAll(id, "'", "''") + `')`,
	} {
		if _, err := pool.Exec(f.ctx, stmt); err != nil {
			t.Fatalf("install adoption trigger: %v", err)
		}
	}
	return dropTrigger
}

// assertAdoptionFailureHeartbeat sends one heartbeat while adoption fails and checks it is recorded with exactly one sanitized store note.
func assertAdoptionFailureHeartbeat(t *testing.T, f *engineDefaultFixture, id string) (context.Context, agentapi.Heartbeat, *[]string) {
	t.Helper()
	notes := new([]string)
	ctx := agentapi.WithFailureObserver(f.ctx, func(stage, reason string) { *notes = append(*notes, stage+"|"+reason) })
	beat := agentapi.Heartbeat{Engines: engineDefaultBothEngines, Agent: "1.4.0", Uptime: 60}
	received, err := f.agent.Heartbeat(ctx, id, beat)
	if err != nil || received.IsZero() {
		t.Fatalf("heartbeat during adoption failure: received=%v err=%v", received, err)
	}
	var seen time.Time
	var installed []string
	if err := f.agent.Pool.QueryRow(f.ctx, `SELECT last_seen_at, installed_engines FROM nodes WHERE id=$1`, id).Scan(&seen, &installed); err != nil {
		t.Fatalf("read heartbeat columns: %v", err)
	}
	if !seen.Equal(received) || !reflect.DeepEqual(installed, engineDefaultBothEngines) {
		t.Fatalf("heartbeat not recorded: last_seen=%v received=%v engines=%v", seen, received, installed)
	}
	if len(*notes) != 1 || !strings.HasPrefix((*notes)[0], agentapi.StageStore+"|") || strings.Contains((*notes)[0], "joost194") {
		t.Fatalf("observer notes=%q, want one sanitized %s failure", *notes, agentapi.StageStore)
	}
	return ctx, beat, notes
}

func TestFleetEngineDefaultMigrationDowngradeReapplyIntegration(t *testing.T) {
	f := newEngineDefaultFixture(t)
	pool := engineDefaultPool(t, f)
	t.Cleanup(func() {
		if err := db.Migrate(context.Background(), pool, "up"); err != nil {
			t.Errorf("restore migrations: %v", err)
		}
	})
	f.saveEngine(t, "ookla")
	pin := 4343
	id := f.createNode(t, "joost194-preupgrade", "joost194-preupgrade-create", &pin)
	f.editOoklaSchedule(t, id, 45, 15)
	f.assertMarker(t, id, "")
	before, rows, revs := f.config(t, id), f.scheduleRows(t, id), f.scheduleRevisions(t, id)
	_, configRev := f.nodeMarker(t, id)
	downgradeAndReapply(t, f, pool)
	f.assertMarker(t, id, "")
	f.saveEngine(t, "librespeed")
	f.heartbeat(t, id, engineDefaultBothEngines)
	f.heartbeat(t, id, engineDefaultBothEngines)
	after := f.config(t, id)
	_, configNow := f.nodeMarker(t, id)
	if !reflect.DeepEqual(after, before) || configNow != configRev || f.scheduleRevisions(t, id) != revs {
		t.Fatalf("older node changed: got %s rev=%d, want %s rev=%d", after.summary(), configNow, before.summary(), configRev)
	}
	if got := f.scheduleRows(t, id); got != rows {
		t.Fatalf("older node engine_schedules changed: got %q, want %q", got, rows)
	}
	if f.primaryEngine(t, id) != "ookla" || string(after.Server) != "4343" {
		t.Fatalf("older node lost ookla primary or pin: %s server=%s", after.summary(), after.Server)
	}
	f.assertMarker(t, id, "")
	f.assertOneSchedulePerEngine(t, id, after)
}

// createPristineOoklaNode creates an unpinned, unedited node while the default is ookla and
// returns a check that its config, schedule rows, revisions, marker and primary are unchanged.
func createPristineOoklaNode(t *testing.T, f *engineDefaultFixture, nodeName string) (string, func(*testing.T)) {
	t.Helper()
	f.saveEngine(t, "ookla")
	id := f.createNode(t, nodeName, nodeName+"-create", nil)
	f.assertMarker(t, id, "")
	before, rows, revs := f.config(t, id), f.scheduleRows(t, id), f.scheduleRevisions(t, id)
	_, configRev := f.nodeMarker(t, id)
	return id, func(t *testing.T) {
		t.Helper()
		after := f.config(t, id)
		_, configNow := f.nodeMarker(t, id)
		if !reflect.DeepEqual(after, before) || configNow != configRev || f.scheduleRevisions(t, id) != revs {
			t.Fatalf("pristine node changed: got %s rev=%d, want %s rev=%d", after.summary(), configNow, before.summary(), configRev)
		}
		if got := f.scheduleRows(t, id); got != rows {
			t.Fatalf("pristine node engine_schedules changed: got %q, want %q", got, rows)
		}
		if after.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" {
			t.Fatalf("pristine node left ookla primary: %s", after.summary())
		}
		f.assertMarker(t, id, "")
		f.assertOneSchedulePerEngine(t, id, after)
	}
}

func TestFleetEngineDefaultPristineOoklaNodeIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, nodeName string
		reapply        bool
	}{
		{name: "ordinary update", nodeName: "pristine-node-update"},
		{name: "downgrade 45 and reapply", nodeName: "pristine-node-reapply", reapply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineDefaultFixture(t)
			id, assertUnchanged := createPristineOoklaNode(t, f, tc.nodeName)
			f.saveEngine(t, "librespeed")
			if tc.reapply {
				pool := engineDefaultPool(t, f)
				t.Cleanup(func() {
					if err := db.Migrate(context.Background(), pool, "up"); err != nil {
						t.Errorf("restore migrations: %v", err)
					}
				})
				// The default is already librespeed at re-upgrade, so a backfill that marks unpinned rows fails here.
				downgradeAndReapply(t, f, pool)
				assertUnchanged(t)
			}
			f.heartbeat(t, id, engineDefaultBothEngines)
			f.heartbeat(t, id, engineDefaultBothEngines)
			assertUnchanged(t)
		})
	}
}

func TestFleetEngineDefaultAdoptionFailureRetriesIntegration(t *testing.T) {
	f := newEngineDefaultFixture(t)
	id, pending := f.newPendingNode(t, "joost194-adopt-fail")
	was := f.scheduleRevisions(t, id)
	_, configRev := f.nodeMarker(t, id)
	dropTrigger := installAdoptionFailTrigger(t, f, id)
	ctx, beat, notes := assertAdoptionFailureHeartbeat(t, f, id)
	f.assertMarker(t, id, "librespeed")
	if got := f.assertEngineDefaultPending(t, id); !reflect.DeepEqual(got, pending) {
		t.Fatalf("failed adoption changed config: got %s, want %s", got.summary(), pending.summary())
	}
	if _, rev := f.nodeMarker(t, id); rev != configRev || f.scheduleRevisions(t, id) != was {
		t.Fatalf("failed adoption moved revisions: config %d->%d", configRev, rev)
	}
	dropTrigger()
	*notes = nil
	if _, err := f.agent.Heartbeat(ctx, id, beat); err != nil || len(*notes) != 0 {
		t.Fatalf("retry heartbeat err=%v notes=%q", err, *notes)
	}
	switched := f.assertEngineDefaultSwitched(t, id, pending)
	f.assertMarker(t, id, "")
	_, configNow := f.nodeMarker(t, id)
	if now := f.primaryRevisions(t, id); !reflect.DeepEqual([]any{configNow, now.engine, now.mirror, now.inSync}, []any{configRev + 1, was.engine + 1, was.schedule + 1, true}) {
		t.Fatalf("config %d->%d engine %d->%d mirror %d->%d inSync=%t, want one adoption", configRev, configNow, was.engine, now.engine, was.schedule, now.mirror, now.inSync)
	}
	f.heartbeat(t, id, engineDefaultBothEngines)
	if got := f.config(t, id); !reflect.DeepEqual(got, switched) {
		t.Fatalf("replay after retry churned config: got %s, want %s", got.summary(), switched.summary())
	}
	f.assertOneSchedulePerEngine(t, id, switched)
}
