//go:build integration

package ownerapi

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jooservices/speedtest/internal/center/catalog"
	"github.com/jooservices/speedtest/internal/center/measurements"
)

// slotFrom starts a known two-hour window: four 30-minute slots at offset 0.
var slotFrom = time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

func slotQ(node string) SlotQuery {
	return SlotQuery{Node: node, Engine: "ookla", From: slotFrom, To: slotFrom.Add(2 * time.Hour)}
}

// seedSlotNode inserts a node with a database-generated id and the required fixture columns.
func seedSlotNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string, color int) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `INSERT INTO nodes (id,name,label,expected_down_mbps,expected_up_mbps,color_slot,host,agent)
		VALUES (gen_random_uuid(),$1,'lbl',300,100,$2,'host','agent/1') RETURNING id::text`, name, color).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// seedSlotSegment confirms an ookla schedule every 30 minutes without quiet hours, a day before slotFrom.
func seedSlotSegment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO measurement_slot_segments (node_id,engine,schedule_revision,config_revision,interval_minutes,
		offset_minutes,schedule_enabled,node_enabled,quiet_start,quiet_end,timezone,effective_from,first_confirmed_at)
		VALUES ($1::uuid,'ookla',1,'1.0',30,0,true,true,'','','UTC',$2,$2)`, node, slotFrom.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// setOverdueGrace stores raw JSON as the grace threshold; an empty raw stores a setting without the key.
func setOverdueGrace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, raw string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO notification_event_settings (event_key,enabled,severity,channels,thresholds)
		VALUES ($1::text,true,'warn',ARRAY['email'],CASE WHEN $3::text = '' THEN '{}'::jsonb ELSE jsonb_build_object($2::text,$3::jsonb) END)
		ON CONFLICT (event_key) DO UPDATE SET thresholds = EXCLUDED.thresholds`, overdueEvent, catalog.OverdueGraceKey, raw); err != nil {
		t.Fatal(err)
	}
}

func slotSum(rep SlotReport) int {
	n := 0
	for _, v := range rep.Totals {
		n += v
	}
	return n
}

func TestSlotReconciliationKnownWindow(t *testing.T) {
	pool, ctx := openPool(t)
	node := seedSlotNode(t, ctx, pool, "slots-known", 1)
	seedSlotSegment(t, ctx, pool, node)
	rep, err := (&Store{DB: pool}).SlotReconciliation(ctx, slotQ(node))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Node != node || rep.Expected != 4 || len(rep.Rows) != 4 || slotSum(rep) != 4 || rep.Totals[4] != 4 ||
		!rep.HistoryComplete || rep.GraceMinutes != catalog.OverdueGraceDefault {
		t.Fatalf("report = %+v", rep)
	}
	for i, row := range rep.Rows {
		if !row.Due.Equal(slotFrom.Add(time.Duration(i)*30*time.Minute)) || row.Due.Location() != time.UTC || row.Revision == "" || row.Category != SlotCategories[4] {
			t.Errorf("row %d = %+v", i, row)
		}
	}
}

func TestSlotReconciliationWithoutHistory(t *testing.T) {
	pool, ctx := openPool(t)
	node := seedSlotNode(t, ctx, pool, "slots-unscheduled", 2)
	rep, err := (&Store{DB: pool}).SlotReconciliation(ctx, slotQ(node))
	if err != nil {
		t.Fatal(err)
	}
	if rep.HistoryComplete || rep.Totals[4] != 0 || slotSum(rep) != rep.Expected || len(rep.Rows) != rep.Expected {
		t.Fatalf("report without history = %+v", rep)
	}
}

func TestSlotReconciliationGraceMinutes(t *testing.T) {
	pool, ctx := openPool(t)
	node := seedSlotNode(t, ctx, pool, "slots-grace", 3)
	seedSlotSegment(t, ctx, pool, node)
	s := &Store{DB: pool}
	grace := func() (int, error) {
		rep, err := s.SlotReconciliation(ctx, slotQ(node))
		return rep.GraceMinutes, err
	}
	if g, err := grace(); err != nil || g != catalog.OverdueGraceDefault {
		t.Fatalf("no setting = %d %v", g, err)
	}
	for raw, want := range map[string]int{"": catalog.OverdueGraceDefault, "10": 10, "10.0": 10} {
		setOverdueGrace(t, ctx, pool, raw)
		if g, err := grace(); err != nil || g != want {
			t.Errorf("grace %q = %d %v, want %d", raw, g, err, want)
		}
	}
	for _, raw := range []string{`"10"`, "10.5", "null", "true", strconv.Itoa(catalog.OverdueGraceMin - 1), strconv.Itoa(catalog.OverdueGraceMax + 1)} {
		setOverdueGrace(t, ctx, pool, raw)
		if g, err := grace(); !errors.Is(err, errSlotGrace) {
			t.Errorf("grace %s = %d %v, want errSlotGrace", raw, g, err)
		}
	}
}

func TestSlotReconciliationRejects(t *testing.T) {
	pool, ctx := openPool(t)
	node := seedSlotNode(t, ctx, pool, "slots-reject", 4)
	s := &Store{DB: pool}
	var unknown string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&unknown); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SlotReconciliation(ctx, slotQ(unknown)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown node = %v", err)
	}
	bad := map[string]SlotQuery{
		"not a uuid":     {Node: "node-1", Engine: "ookla", From: slotFrom, To: slotFrom.Add(time.Hour)},
		"unknown engine": {Node: node, Engine: "iperf3", From: slotFrom, To: slotFrom.Add(time.Hour)},
		"pre-epoch":      {Node: node, Engine: "ookla", From: slotEpoch.Add(-time.Microsecond), To: slotEpoch.Add(time.Hour)},
		"reversed":       {Node: node, Engine: "ookla", From: slotFrom, To: slotFrom},
		"too long":       {Node: node, Engine: "ookla", From: slotFrom.Add(-measurements.MaxWindow - time.Microsecond), To: slotFrom},
		"nanoseconds":    {Node: node, Engine: "ookla", From: slotFrom.Add(time.Nanosecond), To: slotFrom.Add(time.Hour)},
		"future":         {Node: node, Engine: "ookla", From: time.Now().UTC().Truncate(time.Second), To: time.Now().UTC().Add(time.Hour).Truncate(time.Second)},
	}
	for name, q := range bad {
		if _, err := s.SlotReconciliation(ctx, q); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v, want ErrInvalid", name, err)
		}
	}
}
