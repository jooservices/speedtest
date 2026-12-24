//go:build integration

package agentapi

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

const slotFixtureAgent = "1.0.0"

// createSlotNode creates a node with both engines scheduled, which opens one
// current measurement slot segment per engine.
func createSlotNode(ctx context.Context, t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var node string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&node); err != nil {
		t.Fatalf("generate node id: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,installed_engines,primary_engine)
VALUES ($1::uuid,$2,300,100,ARRAY['ookla','librespeed']::text[],'librespeed')`, node, fmt.Sprintf("slot fixture %s", node)); err != nil {
		t.Fatalf("create slot node: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schedules(node_id,interval_minutes,offset_minutes,enabled,revision) VALUES ($1::uuid,30,5,true,2)`, node); err != nil {
		t.Fatalf("create schedule mirror: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision)
VALUES ($1::uuid,'ookla',60,0,true,1),($1::uuid,'librespeed',30,5,true,2)`, node); err != nil {
		t.Fatalf("create engine schedules: %v", err)
	}
	currentSlotConfirmations(ctx, t, pool, node)
	return node
}

// slotConfigRevision returns the advertised revision and checks that the
// config opts into slot evidence and matches the current segments.
func slotConfigRevision(ctx context.Context, t *testing.T, store *Postgres, node string) string {
	t.Helper()
	cfg, err := store.Config(ctx, node)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if cfg["slotEvidence"] != true {
		t.Fatalf("config slotEvidence = %v, want true", cfg["slotEvidence"])
	}
	revision, ok := cfg["revision"].(string)
	if !ok {
		t.Fatalf("config revision = %v, want string", cfg["revision"])
	}
	var matching int
	if err := store.Pool.QueryRow(ctx, `SELECT count(*) FROM measurement_slot_segments WHERE node_id=$1::uuid AND effective_to IS NULL AND config_revision=$2`, node, revision).Scan(&matching); err != nil {
		t.Fatalf("count matching segments: %v", err)
	}
	if matching != 2 {
		t.Fatalf("current segments at revision %q = %d, want 2", revision, matching)
	}
	return revision
}

// currentSlotMinute returns the current inclusive Unix minute by database time.
func currentSlotMinute(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var minute int64
	if err := pool.QueryRow(ctx, `SELECT floor(extract(epoch FROM now())/60)::bigint`).Scan(&minute); err != nil {
		t.Fatalf("current minute: %v", err)
	}
	return minute
}

func currentSlotConfirmations(ctx context.Context, t *testing.T, pool *pgxpool.Pool, node string) map[string]*time.Time {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT engine,first_confirmed_at FROM measurement_slot_segments WHERE node_id=$1::uuid AND effective_to IS NULL`, node)
	if err != nil {
		t.Fatalf("query segments: %v", err)
	}
	defer rows.Close()
	confirmations := map[string]*time.Time{}
	for rows.Next() {
		var engine string
		var at *time.Time
		if err := rows.Scan(&engine, &at); err != nil {
			t.Fatalf("scan segment: %v", err)
		}
		confirmations[engine] = at
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read segments: %v", err)
	}
	if len(confirmations) != 2 {
		t.Fatalf("current segments = %d, want 2", len(confirmations))
	}
	return confirmations
}

func fixtureSlotHeartbeat(evidence *slotevidence.Heartbeat) Heartbeat {
	return Heartbeat{Agent: slotFixtureAgent, SlotEvidence: evidence}
}

func TestHeartbeatConfirmsCurrentSlotRevisionOnce(t *testing.T) {
	pool, ctx := openAgentAPIIntegrationDB(t)
	store := &Postgres{Pool: pool}
	node, other := createSlotNode(ctx, t, pool), createSlotNode(ctx, t, pool)
	revision := slotConfigRevision(ctx, t, store, node)
	if got := slotConfigRevision(ctx, t, store, other); got != revision {
		t.Fatalf("fixture revisions differ: %q and %q", revision, got)
	}

	for _, evidence := range []*slotevidence.Heartbeat{nil, {Revision: "0.0"}} {
		if _, err := store.Heartbeat(ctx, node, fixtureSlotHeartbeat(evidence)); err != nil {
			t.Fatalf("heartbeat with evidence %+v: %v", evidence, err)
		}
		for engine, at := range currentSlotConfirmations(ctx, t, pool, node) {
			if at != nil {
				t.Fatalf("%s confirmed at %v by evidence %+v", engine, *at, evidence)
			}
		}
	}

	current := &slotevidence.Heartbeat{Revision: revision}
	first, err := store.Heartbeat(ctx, node, fixtureSlotHeartbeat(current))
	if err != nil {
		t.Fatalf("confirming heartbeat: %v", err)
	}
	// A repeated acknowledgement must not move the first confirmation.
	if _, err := store.Heartbeat(ctx, node, fixtureSlotHeartbeat(current)); err != nil {
		t.Fatalf("repeated heartbeat: %v", err)
	}
	for engine, at := range currentSlotConfirmations(ctx, t, pool, node) {
		if at == nil || !at.Equal(first) {
			t.Fatalf("%s first_confirmed_at = %v, want %v", engine, at, first)
		}
	}
	for engine, at := range currentSlotConfirmations(ctx, t, pool, other) {
		if at != nil {
			t.Fatalf("other node %s confirmed at %v", engine, *at)
		}
	}
}

func TestHeartbeatSkipsAreIdempotentKnownAndPast(t *testing.T) {
	pool, ctx := openAgentAPIIntegrationDB(t)
	store := &Postgres{Pool: pool}
	node, other := createSlotNode(ctx, t, pool), createSlotNode(ctx, t, pool)
	revision := slotConfigRevision(ctx, t, store, node)
	now := currentSlotMinute(ctx, t, pool)

	skip := func(engine string, from, through int64) slotevidence.Skip {
		return slotevidence.Skip{Engine: engine, Revision: revision, From: from, Through: through}
	}
	send := func(node string, skips ...slotevidence.Skip) error {
		_, err := store.Heartbeat(ctx, node, fixtureSlotHeartbeat(&slotevidence.Heartbeat{Revision: revision, Skips: skips}))
		return err
	}
	assertSkips := func(stage string) {
		t.Helper()
		for fixture, want := range map[string]int{node: 2, other: 1} {
			var got int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM measurement_slot_skips WHERE node_id=$1::uuid`, fixture).Scan(&got); err != nil {
				t.Fatalf("count skips: %v", err)
			}
			if got != want {
				t.Fatalf("%s: skips for node %s = %d, want %d", stage, fixture, got, want)
			}
		}
	}

	accepted := skip("ookla", now, now)
	for range 2 {
		if err := send(node, accepted, skip("librespeed", now, now)); err != nil {
			t.Fatalf("accepted skips: %v", err)
		}
		if err := send(other, accepted); err != nil {
			t.Fatalf("accepted skip on other node: %v", err)
		}
	}
	assertSkips("after replayed skips")

	unknown := accepted
	unknown.Revision = "987654.321"
	for _, tc := range []struct {
		name string
		skip slotevidence.Skip
	}{
		{name: "unknown revision", skip: unknown},
		{name: "future", skip: skip("ookla", now+10, now+10)},
		{name: "before history", skip: skip("ookla", 1, 1)},
	} {
		// Only persistence is part of this contract, not the rejection shape.
		t.Logf("%s skip heartbeat: %v", tc.name, send(node, tc.skip))
	}
	assertSkips("after rejected skips")
}

type storedSlotResult struct {
	status   string
	revision string
	minute   int64
	received *time.Time
	copies   int
}

func readSlotResult(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id string) storedSlotResult {
	t.Helper()
	var row storedSlotResult
	if err := pool.QueryRow(ctx, `SELECT status,COALESCE(slot_revision,''),COALESCE(slot_minute,0),received_at,count(*) OVER () FROM results WHERE id=$1::uuid`, id).
		Scan(&row.status, &row.revision, &row.minute, &row.received, &row.copies); err != nil {
		t.Fatalf("read slot result: %v", err)
	}
	if row.received == nil {
		t.Fatal("slot result received_at is null")
	}
	return row
}

func slotResultPayload(id, revision string, minute int64) []byte {
	data := failedReplayPayload(id, "speedtest: timeout")
	data = change(string(data), "manual", false)
	return change(string(data), "slot", slotevidence.Slot{Revision: revision, Minute: minute})
}

func TestSlotResultPersistsEvidenceAndReplays(t *testing.T) {
	pool, ctx := openAgentAPIIntegrationDB(t)
	store := &Postgres{Pool: pool}
	node := createSlotNode(ctx, t, pool)
	revision := slotConfigRevision(ctx, t, store, node)
	minute := currentSlotMinute(ctx, t, pool)
	var id string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		t.Fatalf("generate result id: %v", err)
	}
	parse := func(revision string, minute int64) Result {
		t.Helper()
		result, err := ParseResult(slotResultPayload(id, revision, minute))
		if err != nil || result.Slot == nil || !result.classOmitted {
			t.Fatalf("parsed legacy slot result = %+v, %v", result, err)
		}
		return result
	}

	if duplicate, err := store.SaveResult(ctx, node, parse(revision, minute)); err != nil || duplicate {
		t.Fatalf("first save = duplicate %t, error %v", duplicate, err)
	}
	stored := readSlotResult(ctx, t, pool, id)
	if stored.status != "failed" || stored.revision != revision || stored.minute != minute {
		t.Fatalf("stored slot result = %q %q %d, want failed %q %d", stored.status, stored.revision, stored.minute, revision, minute)
	}

	if duplicate, err := store.SaveResult(ctx, node, parse(revision, minute)); err != nil || !duplicate {
		t.Fatalf("identical legacy replay = duplicate %t, error %v", duplicate, err)
	}
	for _, changed := range []Result{parse(revision, minute-1), parse("0.0", minute)} {
		if _, err := store.SaveResult(ctx, node, changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("altered slot %+v error = %v, want conflict", *changed.Slot, err)
		}
	}

	got := readSlotResult(ctx, t, pool, id)
	if got.copies != 1 || got.revision != revision || got.minute != minute || !got.received.Equal(*stored.received) {
		t.Fatalf("after replays: copies %d, slot %q/%d, received %v; want 1, %q/%d, %v",
			got.copies, got.revision, got.minute, *got.received, revision, minute, *stored.received)
	}
}
