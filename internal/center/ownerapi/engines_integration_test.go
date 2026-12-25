//go:build integration

package ownerapi

import (
	"errors"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/agentapi"
)

func TestEngineSchedulesCapabilitiesDualWriteAndConfig(t *testing.T) {
	pool, ctx := openPool(t)
	id := seedNode(t, ctx, pool, 7, "multi", nil)
	s := &Store{DB: pool}
	_, tag, err := s.Schedule(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReplaceSchedule(ctx, id, ScheduleInput{Engines: []EngineSchedule{{Engine: "librespeed", Enabled: true}}}, tag); !errors.Is(err, ErrInvalid) {
		t.Fatal("ookla-less schedules accepted", err)
	}
	input := ScheduleInput{Engines: []EngineSchedule{{Engine: "ookla", Interval: 60, Offset: 7, Enabled: true}, {Engine: "librespeed", Enabled: true}}}
	if _, _, err := s.ReplaceSchedule(ctx, id, input, tag); !errors.Is(err, ErrInvalid) {
		t.Fatal("unreported engine accepted", err)
	}
	agent := &agentapi.Postgres{Pool: pool}
	if _, err := agent.Heartbeat(ctx, id, agentapi.Heartbeat{Agent: "multi", Engines: []string{"ookla", "librespeed"}}); err != nil {
		t.Fatal(err)
	}
	before, err := agent.Config(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	view, next, err := s.ReplaceSchedule(ctx, id, input, tag)
	if err != nil {
		t.Fatal(err)
	}
	if next == tag || len(view["engines"].([]map[string]any)) != 2 {
		t.Fatal("ETag/list", view, next)
	}
	var same bool
	if err := pool.QueryRow(ctx, `SELECT (e.interval_minutes,e.offset_minutes,e.enabled)=(s.interval_minutes,s.offset_minutes,s.enabled) FROM engine_schedules e JOIN schedules s USING(node_id) WHERE e.node_id=$1 AND e.engine='ookla'`, id).Scan(&same); err != nil || !same {
		t.Fatal("dual write", err)
	}
	cfg, err := agent.Config(ctx, id)
	if err != nil || cfg["revision"] == before["revision"] {
		t.Fatal("config revision did not change", cfg, err)
	}
	var interval int
	if err := pool.QueryRow(ctx, `SELECT interval_minutes FROM engine_schedules WHERE node_id=$1 AND engine='librespeed'`, id).Scan(&interval); err != nil || interval != 60 {
		t.Fatal("default interval", interval, err)
	}
	if _, _, err := s.ReplaceSchedule(ctx, id, input, tag); !errors.Is(err, ErrStale) {
		t.Fatal("stale overwrite", err)
	}
	var nodeRevisionBeforeDelete int64
	if err := pool.QueryRow(ctx, `SELECT config_revision FROM nodes WHERE id=$1`, id).Scan(&nodeRevisionBeforeDelete); err != nil {
		t.Fatal(err)
	}
	ooklaOnly := ScheduleInput{Engines: []EngineSchedule{{Engine: "ookla", Interval: 45, Offset: 3, Enabled: true}}}
	view, next, err = s.ReplaceSchedule(ctx, id, ooklaOnly, next)
	if err != nil || len(view["engines"].([]map[string]any)) != 1 {
		t.Fatal("drop second engine", view, err)
	}
	var nodeRevisionAfterDelete int64
	if err := pool.QueryRow(ctx, `SELECT config_revision FROM nodes WHERE id=$1`, id).Scan(&nodeRevisionAfterDelete); err != nil {
		t.Fatal(err)
	}
	if nodeRevisionAfterDelete != nodeRevisionBeforeDelete+1 {
		t.Fatalf("removing the secondary with the primary unchanged must advance the confirmation revision: %d -> %d", nodeRevisionBeforeDelete, nodeRevisionAfterDelete)
	}
	var leftover int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM engine_schedules WHERE node_id=$1 AND engine='librespeed'`, id).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatal("librespeed schedule retained", leftover, err)
	}
	if _, _, err := s.ReplaceSchedule(ctx, "00000000-0000-4000-8000-000000000099", ooklaOnly, next); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing node", err)
	}
	t.Log("PASS: unknown capabilities rejected atomically; heartbeat enables LibreSpeed; independent schedules/default 60m; transactional Ookla mirror; stale write rejected; drop removes engine row; missing node; agent config revision changed")
}

func TestPrimaryRoundTripKeepsCanonicalMirrorRevision(t *testing.T) {
	pool, ctx := openPool(t)
	id := seedNode(t, ctx, pool, 8, "roundtrip", nil)
	s := &Store{DB: pool}
	agent := &agentapi.Postgres{Pool: pool}
	if _, err := agent.Heartbeat(ctx, id, agentapi.Heartbeat{Agent: "roundtrip", Engines: []string{"ookla", "librespeed"}}); err != nil {
		t.Fatal(err)
	}
	_, tag, err := s.Schedule(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		in    ScheduleInput
		check bool
	}{
		{in: ScheduleInput{Engines: []EngineSchedule{
			{Engine: "ookla", Interval: 20, Offset: 1, Enabled: true},
			{Engine: "librespeed", Interval: 25, Offset: 2, Enabled: true},
		}}},
		{in: ScheduleInput{Engines: []EngineSchedule{{Engine: "librespeed", Interval: 30, Offset: 5, Enabled: true}}}},
		{in: ScheduleInput{Engines: []EngineSchedule{{Engine: "ookla", Interval: 45, Offset: 3, Enabled: true}}}, check: true},
		{in: ScheduleInput{Interval: 50, Offset: 4, Enabled: true}, check: true},
	}
	for i, step := range steps {
		_, next, err := s.ReplaceSchedule(ctx, id, step.in, tag)
		if err != nil {
			t.Fatal("step", i, err)
		}
		if next == tag {
			t.Errorf("step %d: etag did not advance from %q", i, tag)
		}
		tag = next
		if step.check {
			assertPrimaryMirror(t, s, id)
		}
	}
}

func TestEngineScheduleWriteRecreatesMissingMirror(t *testing.T) {
	pool, ctx := openPool(t)
	id := seedNode(t, ctx, pool, 9, "nomirror", nil)
	s := &Store{DB: pool}
	if _, err := pool.Exec(ctx, `DELETE FROM schedules WHERE node_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	_, tag, err := s.Schedule(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReplaceSchedule(ctx, id, ScheduleInput{Interval: 40, Offset: 2, Enabled: true}, tag); err != nil {
		t.Fatal(err)
	}
	assertPrimaryMirror(t, s, id)
}

func TestResultListAndExportKeepEngineIdentity(t *testing.T) {
	pool, ctx := openPool(t)
	id := seedNode(t, ctx, pool, 7, "engines", nil)
	seedResult(t, ctx, pool, 1, id, time.Now(), "ok", "203.0.113.5")
	seedResult(t, ctx, pool, 2, id, time.Now(), "ok", "203.0.113.5")
	if _, err := pool.Exec(ctx, `UPDATE results SET engine='librespeed' WHERE id=$1`, uid(1002)); err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: pool}
	for _, name := range []string{"", "ookla", "librespeed"} {
		want := name
		if want == "" {
			want = "ookla"
		}
		filter := ResultFilter{Engine: name}
		rows, total, err := store.ListResults(ctx, filter, 1, 100)
		if err != nil || total != 1 || len(rows) != 1 || rows[0]["engine"] != want {
			t.Fatal(name, rows, total, err)
		}
		count := 0
		if err = store.ExportResults(ctx, filter, func(row ResultRow) error {
			count++
			if row.Result["engine"] != want {
				t.Fatal(row)
			}
			return nil
		}); err != nil || count != 1 {
			t.Fatal(name, count, err)
		}
	}
	count := 0
	if err := store.ExportResults(ctx, ResultFilter{AllEngines: true}, func(ResultRow) error { count++; return nil }); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}
