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

const eligibleOtherNodeID = "75000000-0000-4000-8000-0000000000ff"

// awaitSessionBlockedBy returns the PID of a session that waits on a lock held by holder. It fails if done reports
// first or the limit passes.
func awaitSessionBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holder uint32, done <-chan error) uint32 {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, ruleLockWaitLimit)
	defer cancel()
	poll := time.NewTicker(ruleLockPoll)
	defer poll.Stop()
	for {
		var pid int32
		err := pool.QueryRow(wait, `SELECT pid FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)) LIMIT 1`, int(holder)).Scan(&pid)
		if err == nil {
			return uint32(pid)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal("replacement never waited for the test lock:", err)
		}
		select {
		case err := <-done:
			t.Fatalf("replacement finished before reaching the test lock: %v", err)
		case <-wait.Done():
			t.Fatal("replacement never waited for the test lock")
		case <-poll.C:
		}
	}
}

// holdReplacementAfterRuleLock starts the real ReplaceRule of ruleID with in. A test transaction holds the rule's
// alert_state row, which carries a stale streak of 2, so the replacement stops at its streak reset after it has
// taken its locks on the rule and before it commits. It returns that transaction, the replacement's backend PID
// and the replacement's result.
func holdReplacementAfterRuleLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, ruleID string, in alerts.RuleInput) (pgx.Tx, uint32, <-chan error) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO alert_state(rule_id,node_id,consecutive_count,active) VALUES ($1,$2,2,false)`, ruleID, testNodeID); err != nil {
		t.Fatal(err)
	}
	_, etag, err := store.GetRule(ctx, ruleID)
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Rollback(context.Background()) })
	if _, err := blocker.Exec(ctx, `SELECT 1 FROM alert_state WHERE rule_id=$1 FOR UPDATE`, ruleID); err != nil {
		t.Fatal(err)
	}
	replaced := startHeldEvaluation(t, blocker, func() error {
		_, _, err := store.ReplaceRule(ctx, ruleID, in, etag)
		return err
	})
	pid := awaitSessionBlockedBy(t, ctx, pool, blocker.Conn().PgConn().PID(), replaced)
	if !ruleRowLocked(t, ctx, pool, ruleID) {
		t.Fatal("the replacement must hold the rule lock before the evaluation starts")
	}
	return blocker, pid, replaced
}

type eligibilityCase struct {
	name    string
	base    alerts.RuleInput
	before  func(*alerts.RuleInput)
	prepare func(*testing.T, context.Context, *pgxpool.Pool, *alerts.Store, time.Time) func() error
	streak  int
	events  int
}

func measurementEvaluation(_ *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, start time.Time) func() error {
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	return func() error {
		_, err := agent.SaveResult(ctx, testNodeID, pingBreach("75000000-0000-4000-8000-000000000001", start.Add(time.Minute)))
		return err
	}
}

func offlineEvaluation(_ *testing.T, ctx context.Context, _ *pgxpool.Pool, store *alerts.Store, _ time.Time) func() error {
	return func() error { return store.EvaluateOffline(ctx) }
}

// ipSignalEvaluation stores an address change before any rule exists, leaves only its signal pending and returns the drain.
func ipSignalEvaluation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *alerts.Store, start time.Time) func() error {
	agent := &agentapi.Postgres{Pool: pool, Hook: store}
	oldIP, newIP := "203.0.113.91", "203.0.113.92"
	var changed agentapi.Result
	for i, ip := range []*string{&oldIP, &newIP} {
		changed = testResult(fmt.Sprintf("75000000-0000-4000-8000-%012x", 0x11+i), start.Add(time.Duration(i+1)*time.Minute), "ok", ip, 100)
		changed.Engine = "ookla"
		saveAlertResult(t, ctx, agent, changed)
	}
	if _, err := pool.Exec(ctx, `UPDATE ip_change_signals SET consumed_at=now() WHERE consumed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_change_signals(result_id,node_id,ts,from_ip,to_ip) VALUES ($1,$2,$3,$4::inet,$5::inet)
		ON CONFLICT (result_id) DO UPDATE SET consumed_at=NULL`, changed.ID, testNodeID, start.Add(2*time.Minute), oldIP, newIP); err != nil {
		t.Fatal(err)
	}
	return func() error {
		_, err := store.DrainSignals(ctx)
		return err
	}
}

// AC2 regression (PR #96 review): ReplaceRule has locked a rule that the evaluation's snapshot does not match
// (disabled, pinned to another engine or scoped to another node) and is making it eligible. The result evaluation,
// IP-signal drain or offline check waits for it, then uses the committed rule with a fresh streak, while the
// unrelated rule still advances and is never row-locked. Before the fix each finished without waiting and skipped
// the rule (a dropped measurement, a consumed IP signal without its event, a missed offline pass).
func TestAC2EvaluationWaitsForRuleBecomingEligibleIntegration(t *testing.T) {
	ip := alerts.RuleInput{Name: "IP changed", Metric: "ip_changed", Op: "=", Value: 1, ForTests: 1, AllNodes: true,
		Severity: "warn", Channels: []string{"email"}, Enabled: true}
	disable := func(in *alerts.RuleInput) { in.Enabled = false }
	for _, tc := range []eligibilityCase{
		{"measurement-enabled", pingRuleInput("Becoming eligible"), disable, measurementEvaluation, 1, 0},
		{"measurement-engine", pingRuleInput("Becoming eligible"), func(in *alerts.RuleInput) { in.Engine = "librespeed" }, measurementEvaluation, 1, 0},
		{"measurement-scope", pingRuleInput("Becoming eligible"), func(in *alerts.RuleInput) { in.AllNodes, in.NodeIDs = false, []string{eligibleOtherNodeID} }, measurementEvaluation, 1, 0},
		{"ip-enabled", ip, disable, ipSignalEvaluation, 0, 1},
		{"offline-enabled", offlineRuleInput(), disable, offlineEvaluation, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) { runEligibilityCase(t, tc) })
	}
}

func runEligibilityCase(t *testing.T, tc eligibilityCase) {
	pool, ctx := integrationDB(t)
	start := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "becoming-eligible", start, 5)
	addNode(t, ctx, pool, eligibleOtherNodeID, "elsewhere", start.Add(15*time.Minute), 5)
	store := integrationAlertStore(t, pool)
	store.Now = func() time.Time { return start.Add(16 * time.Minute) }
	evaluate := tc.prepare(t, ctx, pool, store, start)
	kept := tc.base
	kept.Name = "Unrelated rule"
	keptID := addRule(t, ctx, store, "eligible-kept", kept)
	ineligible := tc.base
	tc.before(&ineligible)
	target := addRule(t, ctx, store, "eligible-target", ineligible)
	blocker, replacer, replaced := holdReplacementAfterRuleLock(t, ctx, pool, store, target, tc.base)
	done := startHeldEvaluation(t, blocker, evaluate)
	awaitBlockedBy(t, ctx, pool, replacer, done)
	if ruleRowLocked(t, ctx, pool, keptID) {
		t.Fatal("neither the replacement nor the waiting evaluation may lock the unrelated rule")
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-replaced; err != nil {
		t.Fatal("replace rule:", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{target, keptID} {
		assertRuleStreak(t, ctx, pool, id, tc.streak)
		if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_events WHERE rule_id=$1`, id); got != tc.events {
			t.Fatalf("rule %s has %d events, want %d", id, got, tc.events)
		}
	}
	if scalar(t, ctx, pool, `SELECT count(*) FROM ip_change_signals WHERE consumed_at IS NULL`) != 0 {
		t.Fatal("an IP signal was left pending")
	}
}

// evaluateOpen stores a ping breach and runs the alert hook in tx without committing, like one result of an
// ingestion batch.
func evaluateOpen(t *testing.T, ctx context.Context, tx pgx.Tx, store *alerts.Store, result agentapi.Result, ts time.Time) {
	t.Helper()
	if _, err := tx.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES ($1::inet) ON CONFLICT DO NOTHING`, *result.IP); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,ip,threads,server,engine)
		VALUES($1,$2,$3,'ok',100,20,100,1,$4::inet,1,'{"id":1,"name":"Fixture"}'::jsonb,'ookla')`, result.ID, testNodeID, ts, *result.IP); err != nil {
		t.Fatal(err)
	}
	if err := store.AfterResultStored(ctx, tx, testNodeID, result); err != nil {
		t.Fatal(err)
	}
}

// AC2: an open evaluation row-locks only the rule it matched. A replacement of another rule waits for it without
// holding that rule's row, and the same transaction takes its shared lock again for a second result while the
// replacement waits, so there is no deadlock. After the commit the replacement resets the rule it changed.
func TestAC2EvaluationReentersSharedLockWhileReplacementWaitsIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	start := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	addNode(t, ctx, pool, testNodeID, "reentrant-evaluation", start, 30)
	store := integrationAlertStore(t, pool)
	matched := addRule(t, ctx, store, "reenter-matched", pingRuleInput("Matched ping"))
	pinned := pingRuleInput("Pinned ping")
	pinned.Engine = "librespeed"
	ineligible := addRule(t, ctx, store, "reenter-pinned", pinned)
	_, etag, err := store.GetRule(ctx, ineligible)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	first := start.Add(time.Minute)
	evaluateOpen(t, ctx, tx, store, pingBreach("75000000-0000-4000-8000-000000000021", first), first)
	if !ruleRowLocked(t, ctx, pool, matched) || ruleRowLocked(t, ctx, pool, ineligible) {
		t.Fatal("an open evaluation must row-lock only the rule it matched")
	}
	replaced := startHeldEvaluation(t, tx, func() error {
		_, _, err := store.ReplaceRule(ctx, ineligible, pingRuleInput("Pinned ping"), etag)
		return err
	})
	awaitBlockedBy(t, ctx, pool, tx.Conn().PgConn().PID(), replaced)
	if ruleRowLocked(t, ctx, pool, ineligible) {
		t.Fatal("a replacement waiting for evaluations must not hold its rule row yet")
	}
	second := start.Add(2 * time.Minute)
	evaluateOpen(t, ctx, tx, store, pingBreach("75000000-0000-4000-8000-000000000022", second), second)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-replaced; err != nil {
		t.Fatal("replace rule:", err)
	}
	assertRuleStreak(t, ctx, pool, matched, 2)
	assertRuleStreak(t, ctx, pool, ineligible, 0)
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
