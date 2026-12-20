//go:build integration

package alerts_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/alerts"
)

func TestMeasurementRulesKeepEngineStreaksIndependent(t *testing.T) {
	pool, ctx := integrationDB(t)
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "engines", now, 30)
	store := integrationAlertStore(t, pool)
	primary := addRule(t, ctx, store, "primary", alerts.RuleInput{Name: "Primary failures", Metric: "failed", Op: "=", Value: 1, ForTests: 2, AllNodes: true, Severity: "warn", Channels: []string{"email"}, Enabled: true})
	libre := addRule(t, ctx, store, "libre", alerts.RuleInput{Engine: "librespeed", Name: "Libre failures", Metric: "failed", Op: "=", Value: 1, ForTests: 2, AllNodes: true, Severity: "warn", Channels: []string{"email"}, Enabled: true})
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	for i, name := range []string{"ookla", "librespeed", "ookla", "librespeed"} {
		item := testResult(fmt.Sprintf("71000000-0000-4000-8000-%012x", i+1), now.Add(time.Duration(i)*time.Minute), "failed", nil, 0)
		item.Engine = name
		if _, err := agent.SaveResult(ctx, testNodeID, item); err != nil {
			t.Fatal(err)
		}
		if i == 1 && scalar(t, ctx, pool, `SELECT count(*) FROM alert_events`) != 0 {
			t.Fatal("engines advanced each other's streak")
		}
	}
	for _, id := range []string{primary, libre} {
		if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, id) != 1 {
			t.Fatal("missing independent event", id)
		}
	}
	t.Log("PASS: omitted-engine rule follows primary; explicit LibreSpeed rule has an independent consecutive-failure streak")
}

const (
	ruleLockWaitLimit = 10 * time.Second
	ruleLockPoll      = 5 * time.Millisecond
)

func pingRuleInput(name string) alerts.RuleInput {
	return alerts.RuleInput{Name: name, Metric: "ping", Op: ">", Value: 50, ForTests: 3, AllNodes: true,
		Severity: "warn", Channels: []string{"email"}, Enabled: true}
}

func offlineRuleInput() alerts.RuleInput {
	return alerts.RuleInput{Name: "Node offline", Metric: "offline", Op: "=", Value: 1, ForTests: 1, AllNodes: true,
		Severity: "crit", Channels: []string{"email"}, Enabled: true}
}

func pingBreach(id string, ts time.Time) agentapi.Result {
	ip := "203.0.113.90"
	result := testResult(id, ts, "ok", &ip, 100)
	result.Engine = "ookla"
	*result.Ping = 100
	return result
}

func assertRuleStreak(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ruleID string, want int) {
	t.Helper()
	if got := scalar(t, ctx, pool, `SELECT COALESCE(sum(consecutive_count),0)::int FROM alert_state WHERE rule_id=$1`, ruleID); got != want {
		t.Fatalf("rule %s streak = %d, want %d", ruleID, got, want)
	}
}

func replaceUnchanged(t *testing.T, ctx context.Context, store *alerts.Store, id string, in alerts.RuleInput) {
	t.Helper()
	_, etag, err := store.GetRule(ctx, id)
	if err == nil {
		_, _, err = store.ReplaceRule(ctx, id, in, etag)
	}
	if err != nil {
		t.Fatal("replace rule:", err)
	}
}

// ruleRowLocked reports whether another transaction holds FOR SHARE or a stronger lock on the rule row.
// FOR NO KEY UPDATE conflicts with FOR SHARE but not with the foreign-key FOR KEY SHARE that an alert_state
// insert takes. So the probe detects only the evaluator's explicit rule lock, which also blocks ReplaceRule's
// FOR UPDATE.
func ruleRowLocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ruleID string) bool {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(ctx, `SELECT revision FROM alert_rules WHERE id=$1 FOR NO KEY UPDATE NOWAIT`, ruleID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return true
	}
	if err != nil {
		t.Fatal("probe rule lock:", err)
	}
	return false
}

// holdRuleReplacement runs ReplaceRule's lock and streak reset for ruleID, disables the rule and leaves the
// transaction open. It returns the transaction and its backend PID.
func holdRuleReplacement(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ruleID string) (pgx.Tx, uint32) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	for _, statement := range []string{
		`SELECT revision FROM alert_rules WHERE id=$1 FOR UPDATE`,
		`DELETE FROM alert_state WHERE rule_id=$1`,
		`UPDATE alert_rules SET enabled=false,revision=revision+1,updated_at=now() WHERE id=$1`,
	} {
		if _, err := tx.Exec(ctx, statement, ruleID); err != nil {
			t.Fatal(err)
		}
	}
	return tx, tx.Conn().PgConn().PID()
}

// startHeldEvaluation runs evaluate in a goroutine while holder keeps the rule locked. Its cleanup runs before
// holdRuleReplacement's: it rolls the holder back and waits for the goroutine, so a failed test never leaves it
// blocked while the pool closes.
func startHeldEvaluation(t *testing.T, holder pgx.Tx, evaluate func() error) <-chan error {
	t.Helper()
	done, finished := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(finished)
		done <- evaluate()
	}()
	t.Cleanup(func() {
		_ = holder.Rollback(context.Background())
		<-finished
	})
	return done
}

func sessionBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holder uint32) bool {
	t.Helper()
	var blocked bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)))`, int(holder)).Scan(&blocked); err != nil {
		t.Fatal("evaluation never waited for the rule lock:", err)
	}
	return blocked
}

// awaitBlockedBy returns once some session waits on a lock held by holder. It polls that condition at a fixed
// cadence. It fails if the evaluation finishes first or the limit passes.
func awaitBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holder uint32, done <-chan error) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, ruleLockWaitLimit)
	defer cancel()
	poll := time.NewTicker(ruleLockPoll)
	defer poll.Stop()
	for !sessionBlockedBy(t, wait, pool, holder) {
		select {
		case err := <-done:
			t.Fatalf("evaluation finished before the replacement committed: %v", err)
		case <-wait.Done():
			t.Fatal("evaluation never waited for the rule lock")
		case <-poll.C:
		}
	}
}

// AC2: an open evaluation share-locks exactly the rules it matched, so ReplaceRule cannot reset the streak under it.
// An unrelated replacement keeps the streak, and replacing the matched rule resets it.
func TestAC2EvaluationShareLocksOnlyMatchedRulesIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	start := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "rule-locks", start, 30)
	store := integrationAlertStore(t, pool)
	matched := addRule(t, ctx, store, "lock-ping", pingRuleInput("Locked ping"))
	other := addRule(t, ctx, store, "lock-offline", offlineRuleInput())
	result := pingBreach("74000000-0000-4000-8000-000000000001", start.Add(time.Minute))
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES ($1::inet)`, *result.IP); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,ip,threads,server,engine)
		VALUES($1,$2,$3,'ok',100,20,100,1,$4::inet,1,'{"id":1,"name":"Fixture"}'::jsonb,'ookla')`, result.ID, testNodeID, start.Add(time.Minute), *result.IP); err != nil {
		t.Fatal(err)
	}
	if err := store.AfterResultStored(ctx, tx, testNodeID, result); err != nil {
		t.Fatal(err)
	}
	if !ruleRowLocked(t, ctx, pool, matched) || ruleRowLocked(t, ctx, pool, other) {
		t.Fatal("an open evaluation must share-lock exactly the rules it matched")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertRuleStreak(t, ctx, pool, matched, 1)
	replaceUnchanged(t, ctx, store, other, offlineRuleInput())
	assertRuleStreak(t, ctx, pool, matched, 1)
	replaceUnchanged(t, ctx, store, matched, pingRuleInput("Locked ping"))
	assertRuleStreak(t, ctx, pool, matched, 0)
}

// AC2: a result arriving during a replacement waits for it, writes no streak for the replaced configuration
// and still advances the unrelated rule.
func TestAC2ResultEvaluationWaitsForRuleReplacementIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	start := time.Date(2026, 11, 5, 1, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "replace-first", start, 30)
	store := integrationAlertStore(t, pool)
	replaced := addRule(t, ctx, store, "replaced-ping", pingRuleInput("Replaced ping"))
	kept := addRule(t, ctx, store, "kept-ping", pingRuleInput("Kept ping"))
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	holder, pid := holdRuleReplacement(t, ctx, pool, replaced)
	done := startHeldEvaluation(t, holder, func() error {
		_, err := agent.SaveResult(ctx, testNodeID, pingBreach("74000000-0000-4000-8000-000000000002", start.Add(time.Minute)))
		return err
	})
	awaitBlockedBy(t, ctx, pool, pid, done)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertRuleStreak(t, ctx, pool, replaced, 0)
	assertRuleStreak(t, ctx, pool, kept, 1)
}

// AC2: the offline check waits for a replacement holding its rule and records nothing for the replaced configuration.
func TestAC2OfflineCheckWaitsForRuleReplacementIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	old := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "offline-replace-first", old, 5)
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return old.Add(16 * time.Minute) }
	ruleID := addRule(t, ctx, store, "offline-replaced", offlineRuleInput())
	holder, pid := holdRuleReplacement(t, ctx, pool, ruleID)
	done := startHeldEvaluation(t, holder, func() error { return store.EvaluateOffline(ctx) })
	awaitBlockedBy(t, ctx, pool, pid, done)
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertRuleStreak(t, ctx, pool, ruleID, 0)
	if scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, ruleID) != 0 {
		t.Fatal("offline check opened an event for a replaced configuration")
	}
}

// AC3: replacing a pinned rule without an engine keeps the pin, an explicit engine changes it (and wins over
// KeepEngine), and the replacement's channels are stored as sent.
func TestAC3ReplaceRuleKeepsOmittedEnginePinIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	addNode(t, ctx, pool, testNodeID, "engine-pin", time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), 30)
	store := integrationAlertStore(t, pool)
	pinned := pingRuleInput("Pinned ping")
	pinned.Engine = "librespeed"
	id := addRule(t, ctx, store, "engine-pin", pinned)
	for _, step := range []struct {
		engine   string
		keep     bool
		channels []string
		want     string
	}{
		{"", true, []string{"email", "webhook"}, "librespeed"},
		{"ookla", false, []string{"email"}, "ookla"},
		{"librespeed", true, []string{"webhook"}, "librespeed"},
	} {
		_, etag, err := store.GetRule(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		next := pingRuleInput("Pinned ping")
		next.Engine, next.KeepEngine, next.Channels = step.engine, step.keep, step.channels
		got, _, err := store.ReplaceRule(ctx, id, next, etag)
		if err != nil || got.Engine != step.want || !slices.Equal(got.Channels, step.channels) {
			t.Fatalf("replace engine=%q keep=%t: engine=%q channels=%v err=%v", step.engine, step.keep, got.Engine, got.Channels, err)
		}
	}
}
