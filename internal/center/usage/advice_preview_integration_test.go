//go:build integration

package usage_test

import (
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/usage"
)

const (
	ac2ResultComplete1 = "a2c00000-0000-4000-8000-000000000001"
	ac2ResultComplete2 = "a2c00000-0000-4000-8000-000000000002"
	ac2ResultComplete3 = "a2c00000-0000-4000-8000-000000000003"
	ac2ResultFailed    = "a2c00000-0000-4000-8000-000000000004"
	ac2ResultPartial   = "a2c00000-0000-4000-8000-000000000005"
	ac2ResultOld       = "a2c00000-0000-4000-8000-000000000006"
	ac2ResultZero1     = "a2c00000-0000-4000-8000-000000000007"
	ac2ResultZero2     = "a2c00000-0000-4000-8000-000000000008"
)

type ac2Result struct {
	id       string
	age      time.Duration
	status   string
	down, up any
}

func ac2KnownTraffic() []ac2Result {
	return []ac2Result{
		{ac2ResultComplete1, time.Hour, "ok", int64(1000), int64(200)},
		{ac2ResultComplete2, 2 * time.Hour, "degraded", int64(1500), int64(300)},
		{ac2ResultComplete3, 3 * time.Hour, "ok", int64(500), int64(100)},
		{ac2ResultFailed, 4 * time.Hour, "failed", nil, nil},
		{ac2ResultPartial, 5 * time.Hour, "ok", int64(900), nil},
		{ac2ResultOld, 31 * 24 * time.Hour, "ok", int64(9_000_000), int64(9_000_000)},
	}
}

func insertAC2Result(t *testing.T, fixture usageIntegrationFixture, row ac2Result) {
	t.Helper()
	var serverID, server, errValue any = 9, `{"name":"Fixture"}`, nil
	var downMbps, upMbps, ping any = 100.0, 25.0, 8.0
	if row.status == "failed" {
		serverID, server, errValue, downMbps, upMbps, ping = nil, nil, "offline", nil, nil, nil
	}
	_, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,ip,threads,error,bytes_down,bytes_up,engine,isp_id)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,'203.0.113.80',4,$10,$11,$12,'librespeed',NULL)`, row.id, usageNodeB, fixture.now.Add(-row.age), row.status,
		downMbps, upMbps, ping, serverID, server, errValue, row.down, row.up)
	if err != nil {
		t.Fatal(err)
	}
}

// seedAC2NodeBLibreSpeed adds a second eligible schedule on node B saved at 30 minutes.
func seedAC2NodeBLibreSpeed(t *testing.T, fixture usageIntegrationFixture, rows ...ac2Result) {
	t.Helper()
	if _, err := fixture.pool.Exec(fixture.ctx, `DELETE FROM results WHERE node_id=$1 AND engine='librespeed'`, usageNodeB); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO engine_schedules(node_id,engine,interval_minutes,enabled) VALUES($1,'librespeed',30,true)`, usageNodeB); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		insertAC2Result(t, fixture, row)
	}
}

func requireAC2Advice(t *testing.T, fixture usageIntegrationFixture, node, engine string, interval int, budget int64) usage.Advice {
	t.Helper()
	advice, err := fixture.store.Advice(fixture.ctx, node, engine, interval, budget)
	if err != nil {
		t.Fatal(err)
	}
	return advice
}

func requireAC2Float(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("AC2 %s is missing, want %v", name, want)
	}
	if *got != want {
		t.Fatalf("AC2 %s = %v, want %v", name, *got, want)
	}
}

func requireAC2Int(t *testing.T, name string, got *int, want int) {
	t.Helper()
	if got == nil {
		t.Fatalf("AC2 %s is missing, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("AC2 %s = %d, want %d", name, *got, want)
	}
}

func requireAC2Statuses(t *testing.T, advice usage.Advice, current, proposed string) {
	t.Helper()
	if advice.CurrentBudgetStatus != current || advice.ProposedBudgetStatus != proposed {
		t.Fatalf("AC2 budget statuses = %q/%q, want %q/%q: %+v", advice.CurrentBudgetStatus, advice.ProposedBudgetStatus, current, proposed, advice)
	}
}

func requireAC2SavedInterval(t *testing.T, fixture usageIntegrationFixture, want int) {
	t.Helper()
	var interval int
	if err := fixture.pool.QueryRow(fixture.ctx, `SELECT interval_minutes FROM engine_schedules WHERE node_id=$1 AND engine='librespeed'`, usageNodeB).Scan(&interval); err != nil || interval != want {
		t.Fatalf("AC2 preview changed the saved interval to %d, %v", interval, err)
	}
}

func requireAC2AbsentHistory(t *testing.T, advice usage.Advice) {
	t.Helper()
	if advice.SampleCount != 0 || advice.IncompleteSampleCount != 0 || advice.MeasurementAvailable || advice.AverageBytesPerTest != nil ||
		advice.EstimatedBytesPerDay != nil || advice.EstimatedBytesPerMonth != nil || advice.CurrentEstimatedMonthly != nil || advice.ProjectedMonthlyChange != nil || advice.RecommendationStatus != "unavailable" {
		t.Fatalf("AC2 absent history was not labelled as missing evidence: %+v", advice)
	}
}

func requireAC2Exec(t *testing.T, fixture usageIntegrationFixture, query string, args ...any) {
	t.Helper()
	if _, err := fixture.pool.Exec(fixture.ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func requireAC2NoCurrentEstimate(t *testing.T, advice usage.Advice) {
	t.Helper()
	if advice.CurrentIntervalMinutes != nil || advice.CurrentEstimatedMonthly != nil || advice.ProjectedMonthlyChange != nil {
		t.Fatalf("AC2 unscheduled advice still reports a current estimate: %+v", advice)
	}
}

func TestAC2AdvicePreviewCountsAndKnownTrafficChangeIntegration(t *testing.T) {
	fixture := newUsageIntegrationFixture(t)
	seedAC2NodeBLibreSpeed(t, fixture, ac2KnownTraffic()...)
	advice := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 0)
	if advice.SampleCount != 3 || advice.IncompleteSampleCount != 2 || !advice.MeasurementAvailable {
		t.Fatalf("AC2 sample accounting is wrong: %+v", advice)
	}
	requireAC2Float(t, "averageBytesPerTest", advice.AverageBytesPerTest, 1200)
	requireAC2Int(t, "currentIntervalMinutes", advice.CurrentIntervalMinutes, 30)
	requireAC2Float(t, "estimatedBytesPerDay", advice.EstimatedBytesPerDay, 345_600)
	requireAC2Float(t, "estimatedBytesPerMonth", advice.EstimatedBytesPerMonth, 10_368_000)
	requireAC2Float(t, "currentEstimatedBytesPerMonth", advice.CurrentEstimatedMonthly, 1_728_000)
	requireAC2Float(t, "projectedMonthlyBytesChange", advice.ProjectedMonthlyChange, 8_640_000)
	requireAC2Statuses(t, advice, usage.BudgetProjectionNoBudget, usage.BudgetProjectionNoBudget)
	requireAC2SavedInterval(t, fixture, 30)
}

func TestAC2AdvicePreviewSharedBudgetCrossingIntegration(t *testing.T) {
	fixture := newUsageIntegrationFixture(t)
	seedAC2NodeBLibreSpeed(t, fixture, ac2KnownTraffic()...)
	_ = saveBudget(t, fixture, usage.Budget{NodeID: usageNodeB, MonthlyBytes: 5_000_000, Action: "pause"}, "")
	advice := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 0)
	if advice.BudgetScope != usageNodeB || !advice.SharedMeasurementsAvailable || advice.RemainingBudgetBytes <= 0 || advice.RemainingBudgetBytes >= 5_000_000 {
		t.Fatalf("AC2 shared node budget did not reserve the other eligible schedule: %+v", advice)
	}
	requireAC2Statuses(t, advice, usage.BudgetProjectionWithin, usage.BudgetProjectionCrossing)
	requireAC2Float(t, "projectedMonthlyBytesChange", advice.ProjectedMonthlyChange, 8_640_000)
	requireAC2SavedInterval(t, fixture, 30)
}

func TestAC2AdvicePreviewAbsentHistoryAndMissingPeerIntegration(t *testing.T) {
	fixture := newUsageIntegrationFixture(t)
	seedAC2NodeBLibreSpeed(t, fixture)
	absent := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 5_000_000)
	requireAC2AbsentHistory(t, absent)
	requireAC2Int(t, "currentIntervalMinutes", absent.CurrentIntervalMinutes, 30)
	requireAC2Statuses(t, absent, usage.BudgetProjectionMeasurementsMissing, usage.BudgetProjectionMeasurementsMissing)
	peer := requireAC2Advice(t, fixture, usageNodeB, "ookla", 90, 5_000_000)
	if peer.SharedMeasurementsAvailable || peer.SampleCount == 0 || peer.RecommendationStatus != "unavailable" {
		t.Fatalf("AC2 missing peer history was not labelled: %+v", peer)
	}
	requireAC2Statuses(t, peer, usage.BudgetProjectionPeerMissing, usage.BudgetProjectionPeerMissing)
}

func TestAC2AdvicePreviewDisabledNodeIsNotScheduledIntegration(t *testing.T) {
	fixture := newUsageIntegrationFixture(t)
	seedAC2NodeBLibreSpeed(t, fixture, ac2KnownTraffic()...)
	requireAC2Exec(t, fixture, `UPDATE nodes SET enabled=false WHERE id=$1`, usageNodeB)
	advice := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 5_000_000)
	requireAC2NoCurrentEstimate(t, advice)
	requireAC2Float(t, "estimatedBytesPerMonth", advice.EstimatedBytesPerMonth, 10_368_000)
	requireAC2Statuses(t, advice, usage.BudgetProjectionNotScheduled, usage.BudgetProjectionCrossing)
	requireAC2SavedInterval(t, fixture, 30)
}

func TestAC2AdvicePreviewAbsentHistoryUsesTightestLimitIntegration(t *testing.T) {
	fixture := newUsageIntegrationFixture(t)
	seedAC2NodeBLibreSpeed(t, fixture)
	none := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 0)
	requireAC2AbsentHistory(t, none)
	requireAC2Statuses(t, none, usage.BudgetProjectionNoBudget, usage.BudgetProjectionNoBudget)
	// Only node B schedules stay in the global scope, so both limits are measured and the global one is tighter than the first (node) constraint.
	requireAC2Exec(t, fixture, `UPDATE engine_schedules SET enabled=false WHERE node_id<>$1`, usageNodeB)
	_ = saveBudget(t, fixture, usage.Budget{ScopeKey: "global", MonthlyBytes: 1_000_000_000_000, Action: "pause"}, "")
	absent := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 1_000_000_000_000_000)
	requireAC2AbsentHistory(t, absent)
	if absent.BudgetScope != "global" || absent.BudgetBytes != 1_000_000_000_000 || !absent.SharedMeasurementsAvailable || absent.RemainingBudgetBytes != 0 {
		t.Fatalf("AC2 absent history did not report the tightest limit without an estimate: %+v", absent)
	}
	requireAC2Int(t, "currentIntervalMinutes", absent.CurrentIntervalMinutes, 30)
	requireAC2Statuses(t, absent, usage.BudgetProjectionMeasurementsMissing, usage.BudgetProjectionMeasurementsMissing)
}

func TestAC2AdvicePreviewZeroNoBudgetAndExhaustedIntegration(t *testing.T) {
	fixture := newUsageIntegrationFixture(t)
	seedAC2NodeBLibreSpeed(t, fixture,
		ac2Result{ac2ResultZero1, time.Hour, "ok", int64(0), int64(0)},
		ac2Result{ac2ResultZero2, 2 * time.Hour, "ok", int64(0), int64(0)})
	zero := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 0)
	if zero.SampleCount != 2 || zero.IncompleteSampleCount != 0 || !zero.MeasurementAvailable {
		t.Fatalf("AC2 zero-byte samples were treated as missing: %+v", zero)
	}
	requireAC2Float(t, "averageBytesPerTest", zero.AverageBytesPerTest, 0)
	requireAC2Float(t, "projectedMonthlyBytesChange", zero.ProjectedMonthlyChange, 0)
	requireAC2Statuses(t, zero, usage.BudgetProjectionNoBudget, usage.BudgetProjectionNoBudget)
	within := requireAC2Advice(t, fixture, usageNodeB, "librespeed", 5, 5_000_000)
	requireAC2Statuses(t, within, usage.BudgetProjectionWithin, usage.BudgetProjectionWithin)
	exhausted := requireAC2Advice(t, fixture, usageNodeA, "ookla", 60, 1)
	if exhausted.RecommendationStatus != "infeasible" || exhausted.RecommendedInterval != nil {
		t.Fatalf("AC2 exhausted budget was not infeasible: %+v", exhausted)
	}
	requireAC2Statuses(t, exhausted, usage.BudgetProjectionExhausted, usage.BudgetProjectionExhausted)
}
