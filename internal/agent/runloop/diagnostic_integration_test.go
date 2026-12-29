//go:build integration

package runloop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/shared/config"
)

const (
	diagnosticNodeID      = "00000000-0000-4000-8000-000000000243"
	diagnosticOutboxQuery = `SELECT count(*) FROM alert_notification_outbox WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1)`
	diagnosticOpenAlerts  = `SELECT count(*) FROM alert_events WHERE rule_id=$1 AND resolved_at IS NULL`
)

func openRunloopIntegrationDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	values, err := godotenv.Read(filepath.Join("..", "..", "..", ".env"))
	if err != nil {
		t.Fatal("cannot read worktree test configuration")
	}
	for key, value := range values {
		t.Setenv(key, value)
	}
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid worktree test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal("cannot connect to configured worktree database")
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}

// diagnosticChannelsReady marks every rule channel configured; no sender exists, so nothing is delivered.
type diagnosticChannelsReady struct{}

func (diagnosticChannelsReady) ConfiguredChannels(_ context.Context, _ pgx.Tx, channels []string) ([]string, error) {
	return channels, nil
}

func addDiagnosticNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'Diagnostic fixture',100,50)`, diagnosticNodeID); err != nil {
		t.Fatal("could not create diagnostic node")
	}
	if _, err := pool.Exec(ctx, `WITH legacy AS (INSERT INTO schedules(node_id,interval_minutes,offset_minutes,enabled) VALUES ($1,$2,0,true) RETURNING *) INSERT INTO engine_schedules SELECT node_id,'ookla',interval_minutes,offset_minutes,enabled,revision FROM legacy`, diagnosticNodeID, 30); err != nil {
		t.Fatal("could not create diagnostic schedule")
	}
}

func diagnosticAlertStore(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (*alerts.Store, string) {
	t.Helper()
	store := &alerts.Store{DB: pool, AppKey: []byte(strings.Repeat("k", 32)), ChannelReadiness: diagnosticChannelsReady{}}
	data, replay, err := store.CreateRule(ctx, "owner:runloop-test", "diagnostic-failure", alerts.RuleInput{
		Name: "Failures", Metric: "failed", Op: ">=", Value: 1, ForTests: 1, AllNodes: true,
		Severity: "warn", Channels: []string{"email"}, Enabled: true,
	})
	if err != nil || replay {
		t.Fatalf("create alert rule: replay=%t err=%v", replay, err)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &created); err != nil || created.ID == "" {
		t.Fatal("alert create response did not contain an ID")
	}
	return store, created.ID
}

// spooledWireResult parses the unmodified JSON of a spooled row through the real wire parser.
func spooledWireResult(t *testing.T, row any) (agentapi.Result, time.Time) {
	t.Helper()
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal spooled row: %v", err)
	}
	var stamp struct {
		TS string `json:"ts"`
	}
	if err := json.Unmarshal(data, &stamp); err != nil {
		t.Fatalf("decode spooled row: %v", err)
	}
	ts, err := time.Parse(time.RFC3339Nano, stamp.TS)
	if err != nil {
		t.Fatalf("spooled row timestamp: %v", err)
	}
	result, err := agentapi.ParseResult(data)
	if err != nil {
		t.Fatalf("parse spooled result: %v", err)
	}
	return result, ts
}

// diagnosticWireResults returns spooled results and requires strictly increasing timestamps,
// so alert evaluation order is proven rather than assumed.
func diagnosticWireResults(t *testing.T, l *Loop) []agentapi.Result {
	t.Helper()
	rows, err := l.spool.Peek(10)
	if err != nil {
		t.Fatalf("peek spool: %v", err)
	}
	out := make([]agentapi.Result, len(rows))
	var prev time.Time
	for i, row := range rows {
		var ts time.Time
		out[i], ts = spooledWireResult(t, row)
		if i > 0 && !ts.After(prev) {
			t.Fatalf("spooled result %d timestamp is not after its predecessor", i)
		}
		prev = ts
	}
	return out
}

func diagnosticCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, ruleID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, query, ruleID).Scan(&n); err != nil {
		t.Fatalf("count query failed: %v", err)
	}
	return n
}

func assertDiagnosticCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query, ruleID string, want int) {
	t.Helper()
	if n := diagnosticCount(t, ctx, pool, query, ruleID); n != want {
		t.Fatalf("count = %d, want %d for %q", n, want, query)
	}
}

func saveDiagnosticResult(t *testing.T, ctx context.Context, agent *agentapi.Postgres, r agentapi.Result, wantReplay bool) {
	t.Helper()
	replay, err := agent.SaveResult(ctx, diagnosticNodeID, r)
	if err != nil || replay != wantReplay {
		t.Fatalf("save result replay=%v, want %v (err=%v)", replay, wantReplay, err)
	}
}

// assertStoredOutcome joins a diagnostic record by its real result ID to exactly one stored row.
func assertStoredOutcome(t *testing.T, ctx context.Context, pool *pgxpool.Pool, rec map[string]any, wantFailed bool) {
	t.Helper()
	id, _ := rec["id"].(string)
	var n int
	var failed bool
	err := pool.QueryRow(ctx, `SELECT count(*), coalesce(bool_and(status='failed'), false) FROM results WHERE id=$1`, id).Scan(&n, &failed)
	if err != nil || n != 1 || failed != wantFailed {
		t.Fatalf("stored outcomes for diagnostic %s = %d failed=%v, want 1 failed=%v (err=%v)", id, n, failed, wantFailed, err)
	}
}

// stampStep wraps a scripted attempt so its returned engine result carries a fixed
// timestamp. report.FromEngine keeps only whole seconds, so the replay must pin
// attempt times to keep spooled results strictly ordered.
func stampStep(step replayStep, ts time.Time) replayStep {
	return func(ctx context.Context, o engine.Options) (engine.Result, error) {
		res, err := step(ctx, o)
		res.Timestamp = ts
		return res, err
	}
}

func TestStampStepOrdersReplayTimestamps(t *testing.T) {
	base := time.Now().UTC().Truncate(time.Second)
	failAt, recoverAt := base.Add(-2*time.Minute), base.Add(-time.Minute)
	failed, err := stampStep(failStep(engine.Execution), failAt)(t.Context(), engine.Options{})
	if err == nil || failed.Error == "" || !failed.Timestamp.Equal(failAt) {
		t.Fatalf("stamped failure = %+v, %v; want error kept and timestamp %v", failed, err, failAt)
	}
	ok := func(context.Context, engine.Options) (engine.Result, error) { return engine.Result{}, nil }
	recovered, err := stampStep(ok, recoverAt)(t.Context(), engine.Options{})
	if err != nil || !recovered.Timestamp.Equal(recoverAt) {
		t.Fatalf("stamped recovery = %+v, %v; want timestamp %v", recovered, err, recoverAt)
	}
	if recovered.Timestamp.Format(time.RFC3339) <= failed.Timestamp.Format(time.RFC3339) {
		t.Fatalf("recovery timestamp %v not after failure %v at RFC3339 resolution", recovered.Timestamp, failed.Timestamp)
	}
}

func runFailureThenRecovery(t *testing.T, class engine.ErrorClass) ([]agentapi.Result, []map[string]any) {
	t.Helper()
	l, logs := startReplayLoop(t, bootstrap(t))
	base := time.Now().UTC().Truncate(time.Second)
	script := &replayEngine{steps: []replayStep{
		stampStep(failStep(class), base.Add(-2*time.Minute)),
		stampStep(delegateStep(l.cfg.engine), base.Add(-time.Minute)),
	}}
	l.cfg.engine = script.fake()
	if err := l.Run(t.Context()); err == nil {
		t.Fatal("engine failure was lost")
	}
	if err := l.Run(t.Context()); err != nil {
		t.Fatalf("subsequent eligible run failed: %v", err)
	}
	ids := replaySpooledIDs(t, l, []bool{true, false})
	return diagnosticWireResults(t, l), replayDiagnostics(t, logs, ids)
}

func TestScheduledFailureDiagnosticJoinsStoredOutcomeIntegration(t *testing.T) {
	for _, class := range []engine.ErrorClass{engine.Execution, engine.NoRoute} {
		t.Run(string(class), func(t *testing.T) {
			pool, ctx := openRunloopIntegrationDB(t)
			addDiagnosticNode(t, ctx, pool)
			store, ruleID := diagnosticAlertStore(t, ctx, pool)
			results, diagnostics := runFailureThenRecovery(t, class)
			agent := &agentapi.Postgres{Pool: pool, Hook: store}

			saveDiagnosticResult(t, ctx, agent, results[0], false)
			assertStoredOutcome(t, ctx, pool, diagnostics[0], true)
			assertDiagnosticCount(t, ctx, pool, diagnosticOpenAlerts, ruleID, 1)
			assertDiagnosticCount(t, ctx, pool, diagnosticOutboxQuery, ruleID, 1)

			saveDiagnosticResult(t, ctx, agent, results[0], true)
			assertStoredOutcome(t, ctx, pool, diagnostics[0], true)
			assertDiagnosticCount(t, ctx, pool, diagnosticOutboxQuery, ruleID, 1)

			saveDiagnosticResult(t, ctx, agent, results[1], false)
			assertStoredOutcome(t, ctx, pool, diagnostics[1], false)
			assertDiagnosticCount(t, ctx, pool, diagnosticOpenAlerts, ruleID, 0)
			recovered := diagnosticCount(t, ctx, pool, diagnosticOutboxQuery, ruleID)
			if recovered < 1 {
				t.Fatalf("recovery removed queued notifications: %d", recovered)
			}

			saveDiagnosticResult(t, ctx, agent, results[1], true)
			assertStoredOutcome(t, ctx, pool, diagnostics[1], false)
			assertDiagnosticCount(t, ctx, pool, diagnosticOutboxQuery, ruleID, recovered)
		})
	}
}

func TestAC1ScheduledOoklaVersionJoinsStoredOutcomeIntegration(t *testing.T) {
	pool, ctx := openRunloopIntegrationDB(t)
	addDiagnosticNode(t, ctx, pool)
	cfg := bootstrap(t)
	t.Setenv("SPEEDTEST_TEST_OOKLA_STUB", os.Getenv("SPEEDTEST_OOKLA_BINARY"))
	work := t.TempDir()
	calls := filepath.Join(work, "calls")
	t.Setenv("SPEEDTEST_TEST_OOKLA_CALLS", calls)

	const stub = "#!/bin/sh\n" +
		"if [ \"$1\" = --version ]; then\n" +
		"  printf 'version\\n' >> \"$SPEEDTEST_TEST_OOKLA_CALLS\"\n" +
		"  printf '%s\\n' 'Speedtest by Ookla 1.2.0.84 (ea6b6773cf) Linux/x86_64-linux-musl'\n" +
		"  exit 0\n" +
		"fi\n" +
		"printf 'measure\\n' >> \"$SPEEDTEST_TEST_OOKLA_CALLS\"\n" +
		"exec \"$SPEEDTEST_TEST_OOKLA_STUB\" \"$@\"\n"
	binary := filepath.Join(work, "speedtest")
	if err := os.WriteFile(binary, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_OOKLA_BINARY", binary)

	loop, logs := startReplayLoop(t, cfg)
	if err := loop.Run(t.Context()); err != nil {
		t.Fatalf("scheduled synthetic measurement: %v", err)
	}
	ids := replaySpooledIDs(t, loop, []bool{false})
	record := replayDiagnostics(t, logs, ids)[0]
	if record["cliVersion"] != "1.2.0.84" || record["cliVersionSource"] != "local_executable" {
		t.Fatalf("diagnostic version and source = %q, %v", record["cliVersion"], record["cliVersionSource"])
	}
	results := diagnosticWireResults(t, loop)
	saveDiagnosticResult(t, ctx, &agentapi.Postgres{Pool: pool}, results[0], false)
	assertStoredOutcome(t, ctx, pool, record, false)

	content, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	if len(lines) != 2 || lines[0] == lines[1] || !strings.Contains(string(content), "version\n") ||
		!strings.Contains(string(content), "measure\n") {
		t.Fatalf("wrapper calls = %q, want one version and one measurement", lines)
	}
}
