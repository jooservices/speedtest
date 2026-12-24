//go:build integration

package ownerapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/nodes"
	"github.com/jooservices/speedtest/internal/center/schedules"
	"github.com/jooservices/speedtest/internal/center/settings"
)

const engineDefaultPrincipal = "owner:test-user"

var engineDefaultBothEngines = []string{"ookla", "librespeed"}

type engineDefaultSchedule struct {
	Interval int  `json:"interval"`
	Offset   int  `json:"offset"`
	Enabled  bool `json:"enabled"`
}

type engineDefaultScheduleEntry struct {
	Engine string `json:"engine"`
	engineDefaultSchedule
	ServerID json.RawMessage `json:"serverId"`
}

type engineDefaultConfigView struct {
	Revision  string                       `json:"revision"`
	Engine    string                       `json:"engine"`
	Schedule  engineDefaultSchedule        `json:"schedule"`
	Schedules []engineDefaultScheduleEntry `json:"schedules"`
	Server    json.RawMessage              `json:"server"`
}

func (v engineDefaultConfigView) summary() string {
	return fmt.Sprintf("engine=%s revision=%s schedule=%d/%d/%t engines=%d",
		v.Engine, v.Revision, v.Schedule.Interval, v.Schedule.Offset, v.Schedule.Enabled, len(v.Schedules))
}

func (v engineDefaultConfigView) entry(engine string) (engineDefaultScheduleEntry, bool) {
	for _, entry := range v.Schedules {
		if entry.Engine == engine {
			return entry, true
		}
	}
	return engineDefaultScheduleEntry{}, false
}

type engineDefaultFixture struct {
	ctx   context.Context
	fleet *nodes.Service
	agent *agentapi.Postgres
	store *settings.PostgresStore
}

func newEngineDefaultFixture(t *testing.T) *engineDefaultFixture {
	t.Helper()
	pool, ctx := openPool(t)
	cipher, err := settings.NewCipherFromKey(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatalf("settings cipher: %v", err)
	}
	defaults := settings.Defaults("https://center.example.test")
	defaults.Notify.Email.To = "owner@example.test"
	return &engineDefaultFixture{
		ctx:   ctx,
		fleet: nodes.NewService(pool, bytes.Repeat([]byte{0x6d}, 32)),
		agent: &agentapi.Postgres{Pool: pool},
		store: settings.NewPostgresStore(pool, cipher, defaults),
	}
}

func (f *engineDefaultFixture) saveEngine(t *testing.T, engine string) {
	t.Helper()
	current, etag, err := f.store.Get(f.ctx)
	if err != nil {
		t.Fatalf("settings Get: %v", err)
	}
	input := settings.InputOf(current)
	input.Engine = engine
	if _, _, err := f.store.Replace(f.ctx, etag, input); err != nil {
		t.Fatalf("settings Replace(engine=%s): %v", engine, err)
	}
}

func (f *engineDefaultFixture) createNode(t *testing.T, name, key string, server *int) string {
	t.Helper()
	return f.createNodeInput(t, nodes.Input{Name: name, ExpectedDown: 300, ExpectedUp: 100, Threads: 4, Enabled: true, ServerID: server}, key)
}

func (f *engineDefaultFixture) createNodeInput(t *testing.T, input nodes.Input, key string) string {
	t.Helper()
	name := input.Name
	created, replay, err := f.fleet.CreateNode(f.ctx, input, engineDefaultPrincipal, key)
	if err != nil || replay {
		t.Fatalf("CreateNode(%s) replay=%t err=%v", name, replay, err)
	}
	var response struct {
		Node struct {
			ID string `json:"id"`
		} `json:"node"`
	}
	if err := json.Unmarshal(created, &response); err != nil || response.Node.ID == "" {
		t.Fatalf("CreateNode(%s) response has no node id", name)
	}
	return response.Node.ID
}

func (f *engineDefaultFixture) heartbeat(t *testing.T, id string, engines []string) {
	t.Helper()
	beat := agentapi.Heartbeat{Engines: engines, Agent: "1.4.0", Uptime: 60}
	if _, err := f.agent.Heartbeat(f.ctx, id, beat); err != nil {
		t.Fatalf("Heartbeat(engines=%v): %v", engines, err)
	}
}

func (f *engineDefaultFixture) config(t *testing.T, id string) engineDefaultConfigView {
	t.Helper()
	raw, err := f.agent.Config(f.ctx, id)
	if err != nil {
		t.Fatalf("Config: %v", err)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("encode config: %v", err)
	}
	var view engineDefaultConfigView
	if err := json.Unmarshal(encoded, &view); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	return view
}

func (f *engineDefaultFixture) scheduleRows(t *testing.T, id string) string {
	t.Helper()
	var rows string
	err := f.agent.Pool.QueryRow(f.ctx, `SELECT COALESCE(string_agg(engine||':'||interval_minutes||':'||offset_minutes||':'||enabled||':'||revision, ',' ORDER BY engine), '')
FROM engine_schedules WHERE node_id=$1`, id).Scan(&rows)
	if err != nil {
		t.Fatalf("read engine schedules: %v", err)
	}
	return rows
}

func (f *engineDefaultFixture) primaryEngine(t *testing.T, id string) string {
	t.Helper()
	var primary string
	if err := f.agent.Pool.QueryRow(f.ctx, `SELECT primary_engine FROM nodes WHERE id=$1`, id).Scan(&primary); err != nil {
		t.Fatalf("read primary engine: %v", err)
	}
	return primary
}

func (f *engineDefaultFixture) editOoklaSchedule(t *testing.T, id string, interval, offset int) {
	t.Helper()
	owner := &Store{DB: f.agent.Pool}
	_, etag, err := owner.Schedule(f.ctx, id)
	if err != nil {
		t.Fatalf("owner Schedule: %v", err)
	}
	in := ScheduleInput{Interval: interval, Offset: offset, Enabled: true}
	if _, _, err := owner.ReplaceSchedule(f.ctx, id, in, etag); err != nil {
		t.Fatalf("owner ReplaceSchedule(%d/%d): %v", interval, offset, err)
	}
	if got := f.config(t, id); got.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" {
		t.Fatalf("owner schedule edit moved primary off ookla: %s", got.summary())
	}
}

func (f *engineDefaultFixture) assertOneSchedulePerEngine(t *testing.T, id string, view engineDefaultConfigView) {
	t.Helper()
	var total, distinct int
	err := f.agent.Pool.QueryRow(f.ctx, `SELECT count(*), count(DISTINCT engine) FROM engine_schedules WHERE node_id=$1`, id).Scan(&total, &distinct)
	if err != nil {
		t.Fatalf("count engine schedules: %v", err)
	}
	seen := map[string]bool{}
	for _, entry := range view.Schedules {
		if seen[entry.Engine] {
			t.Fatalf("config lists engine %s twice", entry.Engine)
		}
		seen[entry.Engine] = true
	}
	if total != distinct || total != len(view.Schedules) {
		t.Fatalf("engine_schedules rows=%d distinct=%d config entries=%d", total, distinct, len(view.Schedules))
	}
}

func (f *engineDefaultFixture) assertEngineDefaultPending(t *testing.T, id string) engineDefaultConfigView {
	t.Helper()
	view := f.config(t, id)
	if view.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" {
		t.Fatalf("pending default selected an unreported engine: %s", view.summary())
	}
	if entry, ok := view.entry("librespeed"); ok && entry.Enabled {
		t.Fatalf("pending default enabled an unreported librespeed schedule: %s", view.summary())
	}
	return view
}

func (f *engineDefaultFixture) assertEngineDefaultSwitched(t *testing.T, id string, pending engineDefaultConfigView) engineDefaultConfigView {
	t.Helper()
	view := f.config(t, id)
	if view.Engine != "librespeed" || f.primaryEngine(t, id) != "librespeed" || view.Revision == pending.Revision {
		t.Fatalf("confirmed support did not switch to captured default: got %s, pending %s", view.summary(), pending.summary())
	}
	entry, ok := view.entry("librespeed")
	if !ok || view.Schedule != pending.Schedule || entry.engineDefaultSchedule != pending.Schedule {
		t.Fatalf("switched schedule not preserved: got %s, want %d/%d/%t", view.summary(),
			pending.Schedule.Interval, pending.Schedule.Offset, pending.Schedule.Enabled)
	}
	if string(entry.ServerID) != `"auto"` || string(view.Server) != `"auto"` {
		t.Fatalf("librespeed switch received another engine's server: entry=%s config=%s", entry.ServerID, view.Server)
	}
	return view
}

func engineDefaultExistingNodeScenario(t *testing.T, f *engineDefaultFixture) {
	pin := 4242
	id := f.createNode(t, "joost194-existing", "joost194-existing-node-create", &pin)
	f.editOoklaSchedule(t, id, 45, 15)
	before, beforeRows := f.config(t, id), f.scheduleRows(t, id)
	f.saveEngine(t, "librespeed")
	f.heartbeat(t, id, engineDefaultBothEngines)
	f.heartbeat(t, id, engineDefaultBothEngines)
	after := f.config(t, id)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("existing node config changed: got %s, want %s", after.summary(), before.summary())
	}
	if rows := f.scheduleRows(t, id); rows != beforeRows {
		t.Fatalf("existing node engine_schedules changed: got %q, want %q", rows, beforeRows)
	}
	want := engineDefaultSchedule{Interval: 45, Offset: 15, Enabled: true}
	if after.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" || after.Schedule != want || string(after.Server) != "4242" {
		t.Fatalf("existing node lost custom ookla setup: %s server=%s", after.summary(), after.Server)
	}
	f.assertOneSchedulePerEngine(t, id, after)
}

func engineDefaultNewNodeScenario(t *testing.T, f *engineDefaultFixture) {
	f.saveEngine(t, "librespeed")
	id := f.createNode(t, "joost194-new", "joost194-new-node-create", nil)
	pending := f.assertEngineDefaultPending(t, id)
	if string(pending.Server) != `"auto"` {
		t.Fatalf("unpinned node config server=%s, want %q", pending.Server, "auto")
	}
	f.saveEngine(t, "ookla")
	for _, engines := range [][]string{nil, {}} {
		f.heartbeat(t, id, engines)
		if got := f.config(t, id); !reflect.DeepEqual(got, pending) {
			t.Fatalf("heartbeat engines=%v changed config: got %s, want %s", engines, got.summary(), pending.summary())
		}
	}
	f.heartbeat(t, id, engineDefaultBothEngines)
	switched := f.assertEngineDefaultSwitched(t, id, pending)
	switchedRows := f.scheduleRows(t, id)
	f.heartbeat(t, id, engineDefaultBothEngines)
	if got := f.config(t, id); !reflect.DeepEqual(got, switched) {
		t.Fatalf("heartbeat replay churned config: got %s, want %s", got.summary(), switched.summary())
	}
	if rows := f.scheduleRows(t, id); rows != switchedRows {
		t.Fatalf("heartbeat replay changed engine_schedules: got %q, want %q", rows, switchedRows)
	}
	f.assertOneSchedulePerEngine(t, id, switched)
}

func engineDefaultPinnedNewNodeScenario(t *testing.T, f *engineDefaultFixture) {
	f.saveEngine(t, "librespeed")
	pin := 4444
	id := f.createNode(t, "joost194-new-pinned", "joost194-new-pinned-create", &pin)
	f.heartbeat(t, id, engineDefaultBothEngines)
	got := f.config(t, id)
	entry, ok := got.entry("ookla")
	if got.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" || string(got.Server) != "4444" || !ok || string(entry.ServerID) != "4444" {
		t.Fatalf("pinned ookla node lost its pin: %s server=%s", got.summary(), got.Server)
	}
	f.assertOneSchedulePerEngine(t, id, got)
}

func engineDefaultOoklaOnlyScenario(t *testing.T, f *engineDefaultFixture) {
	f.saveEngine(t, "librespeed")
	id := f.createNode(t, "joost194-ookla-only", "joost194-ookla-only-create", nil)
	f.heartbeat(t, id, []string{"ookla"})
	established := f.config(t, id)
	if established.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" {
		t.Fatalf("ookla-only report did not keep fallback: %s", established.summary())
	}
	f.heartbeat(t, id, engineDefaultBothEngines)
	got := f.config(t, id)
	if !reflect.DeepEqual(got, established) || f.primaryEngine(t, id) != "ookla" {
		t.Fatalf("later support flipped established node: got %s, want %s", got.summary(), established.summary())
	}
	f.assertOneSchedulePerEngine(t, id, got)
}

func (f *engineDefaultFixture) pendingDefaultEngine(t *testing.T, id string) *string {
	t.Helper()
	var pending *string
	if err := f.agent.Pool.QueryRow(f.ctx, `SELECT pending_default_engine FROM nodes WHERE id=$1`, id).Scan(&pending); err != nil {
		t.Fatalf("read pending default engine: %v", err)
	}
	return pending
}

func engineDefaultOwnerEditScenario(t *testing.T, f *engineDefaultFixture) {
	f.saveEngine(t, "librespeed")
	id := f.createNode(t, "joost194-owner-edit", "joost194-owner-edit-create", nil)
	if f.pendingDefaultEngine(t, id) == nil {
		t.Fatal("new node has no pending default engine marker before the owner edit")
	}
	f.editOoklaSchedule(t, id, 90, 30)
	if pending := f.pendingDefaultEngine(t, id); pending != nil {
		t.Fatalf("owner schedule edit kept pending marker %q", *pending)
	}
	f.heartbeat(t, id, engineDefaultBothEngines)
	got := f.config(t, id)
	if got.Engine != "ookla" || f.primaryEngine(t, id) != "ookla" {
		t.Fatalf("confirmation moved owner-edited node off ookla: %s", got.summary())
	}
	if _, stored := got.entry("librespeed"); stored {
		t.Fatalf("confirmation stored a librespeed schedule for an owner-edited node: %s", got.summary())
	}
	if pending := f.pendingDefaultEngine(t, id); pending != nil {
		t.Fatalf("confirmation restored pending marker %q", *pending)
	}
	want := engineDefaultSchedule{Interval: 90, Offset: 30, Enabled: true}
	entry, ok := got.entry("ookla")
	if got.Schedule != want || !ok || entry.engineDefaultSchedule != want {
		t.Fatalf("owner schedule edit lost after confirmation: got %s, want 90/30/true", got.summary())
	}
	f.assertOneSchedulePerEngine(t, id, got)
}

func engineDefaultDisabledNewNodeScenario(t *testing.T, f *engineDefaultFixture) {
	f.saveEngine(t, "librespeed")
	input := nodes.Input{Name: "joost194-new-disabled", ExpectedDown: 300, ExpectedUp: 100, Threads: 4, Enabled: false}
	id := f.createNodeInput(t, input, "joost194-new-disabled-create")
	pending := f.assertEngineDefaultPending(t, id)
	f.heartbeat(t, id, engineDefaultBothEngines)
	switched := f.assertEngineDefaultSwitched(t, id, pending)
	var enabled bool
	if err := f.agent.Pool.QueryRow(f.ctx, `SELECT enabled FROM nodes WHERE id=$1`, id).Scan(&enabled); err != nil {
		t.Fatalf("read node enabled: %v", err)
	}
	if enabled {
		t.Fatalf("engine default adoption enabled a node created disabled: %s", switched.summary())
	}
	f.assertOneSchedulePerEngine(t, id, switched)
}

func TestFleetEngineDefaultOnlyAffectsNewConfirmedNodesIntegration(t *testing.T) {
	f := newEngineDefaultFixture(t)
	t.Run("existing node keeps schedule and pin", func(t *testing.T) { engineDefaultExistingNodeScenario(t, f) })
	t.Run("new unpinned node switches once after confirmed support", func(t *testing.T) { engineDefaultNewNodeScenario(t, f) })
	t.Run("new pinned ookla node keeps pin", func(t *testing.T) { engineDefaultPinnedNewNodeScenario(t, f) })
	t.Run("first ookla-only report establishes fallback", func(t *testing.T) { engineDefaultOoklaOnlyScenario(t, f) })
	t.Run("owner schedule edit before confirmation wins", func(t *testing.T) { engineDefaultOwnerEditScenario(t, f) })
	t.Run("new disabled node switches and stays disabled", func(t *testing.T) { engineDefaultDisabledNewNodeScenario(t, f) })
}

var errEvaluationLockProbe = errors.New("evaluation lock probe")

// budgetFirstProbeHook takes the budget evaluation lock in the first hook phase ingestion offers
// and then aborts, so the probe needs no valid stored result.
type budgetFirstProbeHook struct{}

func (budgetFirstProbeHook) LockResultEvaluation(ctx context.Context, tx pgx.Tx) (context.Context, error) {
	if err := schedules.LockBudgetEvaluation(ctx, tx); err != nil {
		return ctx, err
	}
	return ctx, errEvaluationLockProbe
}

func (budgetFirstProbeHook) AfterResultStored(ctx context.Context, tx pgx.Tx, _ string, _ agentapi.Result) error {
	if err := schedules.LockBudgetEvaluation(ctx, tx); err != nil {
		return err
	}
	return errEvaluationLockProbe
}

// waitForLockWaiter returns once any other backend queues on a lock. It fails fast when the writer
// finishes first or never queues.
func (f *engineDefaultFixture) waitForLockWaiter(t *testing.T, ctx context.Context, holderPID int, done <-chan error) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		if err := f.agent.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND $1=ANY(pg_blocking_pids(pid)))`, holderPID).Scan(&waiting); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("writer finished without waiting for the held budget lock: %v", err)
		case <-deadline.C:
			t.Fatal("writer never queued on the held budget lock")
		case <-tick.C:
		}
	}
}

// assertBudgetBeforeNode holds the budget lock in another transaction, waits until write queues on
// it and proves with NOWAIT that write does not hold the node row. Old node-then-budget ingestion
// fails here immediately instead of deadlocking.
func (f *engineDefaultFixture) assertBudgetBeforeNode(t *testing.T, id string, write func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	holder, err := f.agent.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin budget holder: %v", err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if err := schedules.LockBudgetEvaluation(ctx, holder); err != nil {
		t.Fatalf("hold budget lock: %v", err)
	}
	var holderPID int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("read budget holder PID: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- write(ctx) }()
	f.waitForLockWaiter(t, ctx, holderPID, done)
	if _, err := holder.Exec(ctx, `SELECT id FROM nodes WHERE id=$1 FOR NO KEY UPDATE NOWAIT`, id); err != nil {
		t.Fatalf("writer holds the node row while waiting for the budget lock: %v", err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatalf("release budget holder: %v", err)
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal("writer did not finish after the budget lock was released")
	}
	return nil
}

func TestEvaluationLockOrderBudgetBeforeNodeIntegration(t *testing.T) {
	f := newEngineDefaultFixture(t)
	t.Run("result ingestion", func(t *testing.T) {
		id := f.createNode(t, "joost194-lock-ingest", "joost194-lock-ingest-create", nil)
		ingest := &agentapi.Postgres{Pool: f.agent.Pool, Hook: agentapi.ResultHookChain{budgetFirstProbeHook{}}}
		message := "synthetic connection failure"
		result := agentapi.Result{
			ID:       "00000000-0000-4000-8000-000000000194",
			TS:       time.Now().UTC().Format(time.RFC3339Nano),
			Engine:   "ookla",
			Status:   "failed",
			Threads:  1,
			Error:    &message,
			Raw:      json.RawMessage("{}"),
			Warnings: []string{},
		}
		err := f.assertBudgetBeforeNode(t, id, func(ctx context.Context) error {
			_, err := ingest.SaveResult(ctx, id, result)
			return err
		})
		if !errors.Is(err, errEvaluationLockProbe) {
			t.Fatalf("ingestion = %v, want the pre-node probe abort", err)
		}
	})
	t.Run("pending heartbeat", func(t *testing.T) {
		f.saveEngine(t, "librespeed")
		id := f.createNode(t, "joost194-lock-heartbeat", "joost194-lock-heartbeat-create", nil)
		if f.pendingDefaultEngine(t, id) == nil {
			t.Fatal("new node has no pending marker")
		}
		beat := agentapi.Heartbeat{Engines: engineDefaultBothEngines, Agent: "1.4.0", Uptime: 60}
		err := f.assertBudgetBeforeNode(t, id, func(ctx context.Context) error {
			_, err := f.agent.Heartbeat(ctx, id, beat)
			return err
		})
		if err != nil {
			t.Fatalf("pending heartbeat: %v", err)
		}
		if pending := f.pendingDefaultEngine(t, id); pending != nil {
			t.Fatalf("pending heartbeat kept marker %q", *pending)
		}
	})
}

const nodeOoklaRevisionsSQL = `SELECT s.revision::bigint, e.revision::bigint
FROM schedules s
JOIN engine_schedules e ON e.node_id = s.node_id
WHERE s.node_id = $1 AND e.engine = 'ookla'`

type scheduleRevisions struct{ schedule, engine int64 }

func (f *engineDefaultFixture) scheduleRevisions(t *testing.T, id string) scheduleRevisions {
	t.Helper()
	var got scheduleRevisions
	if err := f.agent.Pool.QueryRow(f.ctx, nodeOoklaRevisionsSQL, id).Scan(&got.schedule, &got.engine); err != nil {
		t.Fatalf("read node %s ookla schedule revisions: %v", id, err)
	}
	return got
}

func (f *engineDefaultFixture) saveStagger(t *testing.T, stagger bool) {
	t.Helper()
	current, etag, err := f.store.Get(f.ctx)
	if err != nil {
		t.Fatalf("settings Get: %v", err)
	}
	input := settings.InputOf(current)
	input.Stagger = stagger
	if _, _, err := f.store.Replace(f.ctx, etag, input); err != nil {
		t.Fatalf("settings Replace(stagger=%t): %v", stagger, err)
	}
}

func (f *engineDefaultFixture) assertRuleChangeMovesRevisionsOnce(t *testing.T, id string, stagger bool) {
	t.Helper()
	before, was := f.config(t, id), f.scheduleRevisions(t, id)
	f.saveStagger(t, stagger)
	if now := f.scheduleRevisions(t, id); now.schedule != was.schedule+1 || now.engine != was.engine+1 {
		t.Fatalf("stagger=%t: revisions schedule %d->%d engine %d->%d, want each +1",
			stagger, was.schedule, now.schedule, was.engine, now.engine)
	}
	if after := f.config(t, id); after.Revision == before.Revision {
		t.Fatalf("stagger=%t: config revision did not move: %s", stagger, after.summary())
	}
}

func TestFleetScheduleRuleChangeMovesRevisionsOnceIntegration(t *testing.T) {
	f := newEngineDefaultFixture(t)
	id := f.createNode(t, "joost194-rule-change", "joost194-rule-change-create", nil)
	current, _, err := f.store.Get(f.ctx)
	if err != nil {
		t.Fatalf("settings Get: %v", err)
	}
	// On a fresh fixture the first change is the first settings save; the second proves a later change too.
	for _, stagger := range []bool{!current.Stagger, current.Stagger} {
		f.assertRuleChangeMovesRevisionsOnce(t, id, stagger)
	}
}

const engineDefaultRaceTimeout = 30 * time.Second

type nodePrimaryRevisions struct {
	engine, mirror int64
	inSync         bool
}

const nodePrimaryRevisionsSQL = `SELECT e.revision::bigint, m.revision::bigint,
 (m.interval_minutes,m.offset_minutes,m.enabled)=(e.interval_minutes,e.offset_minutes,e.enabled)
FROM nodes n
JOIN engine_schedules e ON e.node_id = n.id AND e.engine = n.primary_engine
JOIN schedules m ON m.node_id = n.id
WHERE n.id = $1`

func (f *engineDefaultFixture) primaryRevisions(t *testing.T, id string) nodePrimaryRevisions {
	t.Helper()
	var got nodePrimaryRevisions
	if err := f.agent.Pool.QueryRow(f.ctx, nodePrimaryRevisionsSQL, id).Scan(&got.engine, &got.mirror, &got.inSync); err != nil {
		t.Fatalf("read node %s primary schedule revisions: %v", id, err)
	}
	return got
}

// nodeMarker returns the pending default engine ("" when NULL) and the node config revision.
func (f *engineDefaultFixture) nodeMarker(t *testing.T, id string) (string, int64) {
	t.Helper()
	var marker *string
	var revision int64
	err := f.agent.Pool.QueryRow(f.ctx, `SELECT pending_default_engine::text, config_revision::bigint FROM nodes WHERE id=$1`, id).Scan(&marker, &revision)
	if err != nil {
		t.Fatalf("read node %s marker: %v", id, err)
	}
	if marker == nil {
		return "", revision
	}
	return *marker, revision
}

func (f *engineDefaultFixture) assertMarker(t *testing.T, id, want string) {
	t.Helper()
	if got, _ := f.nodeMarker(t, id); got != want {
		t.Fatalf("pending_default_engine=%q, want %q", got, want)
	}
}

func (f *engineDefaultFixture) newPendingNode(t *testing.T, name string) (string, engineDefaultConfigView) {
	t.Helper()
	f.saveEngine(t, "librespeed")
	id := f.createNode(t, name, name+"-create", nil)
	f.assertMarker(t, id, "librespeed")
	return id, f.assertEngineDefaultPending(t, id)
}

func (f *engineDefaultFixture) confirmOp(id string) func(context.Context) error {
	return func(ctx context.Context) error {
		beat := agentapi.Heartbeat{Engines: engineDefaultBothEngines, Agent: "1.4.0", Uptime: 60}
		_, err := f.agent.Heartbeat(ctx, id, beat)
		return err
	}
}

func (f *engineDefaultFixture) staggerOp(stagger bool) func(context.Context) error {
	return func(ctx context.Context) error {
		current, etag, err := f.store.Get(ctx)
		if err != nil {
			return err
		}
		input := settings.InputOf(current)
		input.Stagger = stagger
		_, _, err = f.store.Replace(ctx, etag, input)
		return err
	}
}

// runConcurrently releases all ops at once behind a barrier and waits with a bounded timeout.
// Ops never touch t; only the calling test goroutine may fail the test.
func runConcurrently(t *testing.T, parent context.Context, ops ...func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, engineDefaultRaceTimeout)
	defer cancel()
	errs := make([]error, len(ops))
	start, finished := make(chan struct{}), make(chan struct{})
	var ready, done sync.WaitGroup
	for i, op := range ops {
		ready.Add(1)
		done.Add(1)
		go func(i int, op func(context.Context) error) {
			defer done.Done()
			ready.Done()
			<-start
			errs[i] = op(ctx)
		}(i, op)
	}
	ready.Wait()
	close(start)
	go func() { done.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatalf("concurrent operations did not finish within %s: %v", engineDefaultRaceTimeout, ctx.Err())
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent operation %d: %v", i, err)
		}
	}
}

func engineDefaultStaleOwnerEditScenario(t *testing.T, f *engineDefaultFixture) {
	id, pending := f.newPendingNode(t, "joost194-stale-edit")
	owner := &Store{DB: f.agent.Pool}
	_, etag, err := owner.Schedule(f.ctx, id)
	if err != nil {
		t.Fatalf("owner Schedule: %v", err)
	}
	in := ScheduleInput{Interval: 45, Offset: 15, Enabled: true}
	if _, _, err := owner.ReplaceSchedule(f.ctx, id, in, etag+"-stale"); !errors.Is(err, ErrStale) {
		t.Fatalf("stale ReplaceSchedule err=%v, want ErrStale", err)
	}
	f.assertMarker(t, id, "librespeed")
	if got := f.assertEngineDefaultPending(t, id); !reflect.DeepEqual(got, pending) {
		t.Fatalf("stale edit changed config: got %s, want %s", got.summary(), pending.summary())
	}
	f.heartbeat(t, id, engineDefaultBothEngines)
	switched := f.assertEngineDefaultSwitched(t, id, pending)
	f.assertMarker(t, id, "")
	f.assertOneSchedulePerEngine(t, id, switched)
}

func engineDefaultConcurrentConfirmScenario(t *testing.T, f *engineDefaultFixture) {
	id, pending := f.newPendingNode(t, "joost194-concurrent-confirm")
	was := f.scheduleRevisions(t, id)
	_, config := f.nodeMarker(t, id)
	confirm := f.confirmOp(id)
	runConcurrently(t, f.ctx, confirm, confirm, confirm, confirm)
	switched := f.assertEngineDefaultSwitched(t, id, pending)
	marker, configNow := f.nodeMarker(t, id)
	now := f.primaryRevisions(t, id)
	if marker != "" || configNow != config+1 || now.engine != was.engine+1 || now.mirror != was.schedule+1 || !now.inSync {
		t.Fatalf("marker=%q config %d->%d engine %d->%d mirror %d->%d inSync=%t, want one adoption",
			marker, config, configNow, was.engine, now.engine, was.schedule, now.mirror, now.inSync)
	}
	f.assertOneSchedulePerEngine(t, id, switched)
}

func engineDefaultConcurrentStaggerScenario(t *testing.T, f *engineDefaultFixture) {
	id, pending := f.newPendingNode(t, "joost194-concurrent-stagger")
	current, _, err := f.store.Get(f.ctx)
	if err != nil {
		t.Fatalf("settings Get: %v", err)
	}
	was := f.scheduleRevisions(t, id)
	runConcurrently(t, f.ctx, f.staggerOp(!current.Stagger), f.confirmOp(id))
	switched := f.assertEngineDefaultSwitched(t, id, pending)
	f.assertMarker(t, id, "")
	// Either order must deliver both moves: the stagger bump and the adoption.
	if now := f.primaryRevisions(t, id); now.engine != was.engine+2 || now.mirror != was.schedule+2 || !now.inSync {
		t.Fatalf("engine %d->%d mirror %d->%d inSync=%t, want each +2 and mirror in sync",
			was.engine, now.engine, was.schedule, now.mirror, now.inSync)
	}
	if saved, _, err := f.store.Get(f.ctx); err != nil || saved.Stagger == current.Stagger {
		t.Fatalf("stagger save lost: stagger=%t err=%v", saved.Stagger, err)
	}
	f.assertOneSchedulePerEngine(t, id, switched)
}

func TestFleetEngineDefaultConcurrencyIntegration(t *testing.T) {
	f := newEngineDefaultFixture(t)
	t.Run("stale owner schedule edit keeps marker", func(t *testing.T) { engineDefaultStaleOwnerEditScenario(t, f) })
	t.Run("concurrent confirmations adopt once", func(t *testing.T) { engineDefaultConcurrentConfirmScenario(t, f) })
	t.Run("concurrent stagger save and confirmation keep both revisions", func(t *testing.T) { engineDefaultConcurrentStaggerScenario(t, f) })
}
