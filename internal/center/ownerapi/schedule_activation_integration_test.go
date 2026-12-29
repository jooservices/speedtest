//go:build integration

package ownerapi

import (
	"errors"
	"testing"
)

func TestActivatePausedNodeWithReviewedSchedule(t *testing.T) {
	for _, selected := range []string{"ookla", "librespeed"} {
		t.Run(selected, func(t *testing.T) {
			pool, ctx := openPool(t)
			node := seedNode(t, ctx, pool, 2, "consent fixture", nil)
			if _, err := pool.Exec(ctx, "UPDATE nodes SET enabled=false WHERE id=$1", node); err != nil {
				t.Fatal(err)
			}
			s := &Store{DB: pool}
			state := func() (enabled bool, engine string, revision int64) {
				t.Helper()
				if err := s.DB.QueryRow(ctx, "SELECT enabled,primary_engine,config_revision FROM nodes WHERE id=$1", node).
					Scan(&enabled, &engine, &revision); err != nil {
					t.Fatal(err)
				}
				return
			}
			enabled, original, before := state()
			if enabled || original != "ookla" {
				t.Fatalf("unexpected fixture: %v %s", enabled, original)
			}
			if _, err := pool.Exec(ctx, "UPDATE nodes SET installed_engines=ARRAY['ookla'] WHERE id=$1", node); err != nil {
				t.Fatal(err)
			}
			_, reviewed, err := s.Schedule(ctx, node)
			if err != nil {
				t.Fatal(err)
			}
			choose := func(name string) ScheduleInput {
				return ScheduleInput{Activate: true, Engines: []EngineSchedule{{Engine: name, Interval: 30, Offset: 6, Enabled: true}}}
			}
			unchanged := func() {
				t.Helper()
				if on, engine, rev := state(); on || engine != original || rev != before {
					t.Fatalf("rejected activation modified the node: %v %s %d", on, engine, rev)
				}
				if _, tag, err := s.Schedule(ctx, node); err != nil || tag != reviewed {
					t.Fatalf("rejected activation modified the schedule: %q %v", tag, err)
				}
			}
			cases := []struct {
				name, tag string
				input     ScheduleInput
				expect    error
			}{
				{"stale", "\"stale\"", choose("ookla"), ErrStale},
				{"unavailable", reviewed, choose("librespeed"), ErrEngineUnavailable},
				{"missing", reviewed, ScheduleInput{Activate: true}, ErrInvalid},
				{"disabled", reviewed, ScheduleInput{Activate: true, Engines: []EngineSchedule{{Engine: "ookla"}}}, ErrInvalid},
			}
			for _, tc := range cases {
				if _, _, err := s.ReplaceSchedule(ctx, node, tc.input, tc.tag); !errors.Is(err, tc.expect) {
					t.Fatalf("%s: %v, want %v", tc.name, err, tc.expect)
				}
				unchanged()
			}
			if _, err := pool.Exec(ctx, "UPDATE nodes SET installed_engines=ARRAY['ookla','librespeed'] WHERE id=$1", node); err != nil {
				t.Fatal(err)
			}
			view, activated, err := s.ReplaceSchedule(ctx, node, choose(selected), reviewed)
			if err != nil || activated == reviewed || view["engine"] != selected {
				t.Fatalf("activation: %v %q %v", view, activated, err)
			}
			if on, engine, rev := state(); !on || engine != selected || rev != before+1 {
				t.Fatalf("persisted activation: %v %s %d (original revision %d)", on, engine, rev, before)
			}
			if _, _, err := s.ReplaceSchedule(ctx, node, choose(selected), activated); !errors.Is(err, ErrConflict) {
				t.Fatalf("repeated activation: %v", err)
			}
			if _, tag, err := s.Schedule(ctx, node); err != nil || tag != activated {
				t.Fatalf("rejected replay changed schedule: %q %v", tag, err)
			}
		})
	}
}
