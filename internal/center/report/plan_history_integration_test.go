//go:build integration

package report_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jooservices/speedtest/internal/center/report"
)

// JOOST-252 plan history fixtures. Triggers stamp versions with transaction time, so the tests move recorded
// rows to fixed October 2026 bounds with restamp instead of sleeping.
const (
	historyNode  = "00000000-0000-4000-8000-000000002520"
	mismatchNode = "00000000-0000-4000-8000-000000002521"
	singleNode   = "00000000-0000-4000-8000-000000002522"
	triggerNode  = "00000000-0000-4000-8000-000000002523"
	coalesceNode = "00000000-0000-4000-8000-000000002524"
	historyFPTIP = "203.0.113.91"
	historyVNIP  = "203.0.113.90"
)

func TestPlanHistorySplitsEditedPlanPeriods(t *testing.T) {
	pool, ctx := openPool(t)
	_, fpt := historyISPs(t, ctx, pool)
	plan := historyNodeOnPlan(t, ctx, pool, historyNode, fpt, fpt, historyFPTIP)
	historySample(t, ctx, pool, 4001, historyNode, "2026-10-02T10:00:00Z", historyFPTIP)
	historySample(t, ctx, pool, 4002, historyNode, "2026-10-06T10:00:00Z", historyFPTIP)
	mustExec(t, ctx, pool, `UPDATE isp_plans SET advertised_down_mbps=200, advertised_up_mbps=100 WHERE id=$1::uuid`, plan)
	restamp(t, ctx, pool, "node_plan_assignments", "node_id", historyNode, "2026-09-01T00:00:00Z", "2026-09-15T00:00:00Z")
	restamp(t, ctx, pool, "isp_plan_versions", "plan_id", plan, "2026-10-05T00:00:00Z", "2026-10-15T00:00:00Z")
	historySample(t, ctx, pool, 4003, historyNode, "2026-10-15T00:00:00Z", historyFPTIP)
	historySample(t, ctx, pool, 4004, historyNode, "2026-10-20T10:00:00Z", historyFPTIP)
	// Stored after the edit, but measured while the original version was in force.
	historySample(t, ctx, pool, 4005, historyNode, "2026-10-12T10:00:00Z", historyFPTIP)
	checkEditedOctober(t, ctx, pool, fpt)
	mustExec(t, ctx, pool, `UPDATE isp_plans SET advertised_down_mbps=300, advertised_up_mbps=150 WHERE id=$1::uuid`, plan)
	wantEqual(t, "versions after a further edit", len(historyIDs(t, ctx, pool, "isp_plan_versions", "plan_id", plan)), 3)
	checkEditedOctober(t, ctx, pool, fpt)
}

// checkEditedOctober asserts the October periods around the 100 to 200 Mbps edit, with 80/50 Mbps samples.
func checkEditedOctober(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fpt string) {
	t.Helper()
	row := rowFor(t, octoberReport(t, ctx, pool, ""), &fpt, historyNode)
	wantEqual(t, "tests", row.Tests, 5)
	wantEqual(t, "periods", len(row.PlanPeriods), 3)
	wantEqual(t, "coverage", row.PlanCoverage, "partial")
	wantEqual(t, "unmatched tests", row.UnmatchedTests, 1)
	wantEqual(t, "legacy fields stay empty", row.Plan == nil && row.AdvertisedDown == nil && row.DeliveredPct == nil, true)
	before, first, second := row.PlanPeriods[0], row.PlanPeriods[1], row.PlanPeriods[2]
	wantEqual(t, "before history quality", before.Quality, "unknown_history")
	wantEqual(t, "expected is not the contract", before.Plan == nil && before.PlanDown == nil && before.PlanDownPct == nil, true)
	wantFloat(t, "separate expected target", before.ExpectedDown, 300)
	wantTime(t, "before history from", before.EffectiveFrom, "2026-10-01T00:00:00Z")
	wantTime(t, "before history ends at the first version", before.EffectiveTo, "2026-10-05T00:00:00Z")
	wantMatched(t, "100 Mbps version", first.Quality, first.PlanDownPct, first.PlanUpPct, 80, 100)
	wantEqual(t, "100 Mbps tests", first.Tests, 2)
	wantTime(t, "100 Mbps from", first.EffectiveFrom, "2026-10-05T00:00:00Z")
	wantTime(t, "100 Mbps to", first.EffectiveTo, "2026-10-15T00:00:00Z")
	wantMatched(t, "200 Mbps version", second.Quality, second.PlanDownPct, second.PlanUpPct, 40, 50)
	wantTime(t, "200 Mbps from", second.EffectiveFrom, "2026-10-15T00:00:00Z")
	wantTime(t, "200 Mbps to", second.EffectiveTo, "2026-11-01T00:00:00Z")
	wantEqual(t, "boundary sample", second.FirstSample.Equal(mustTime(t, "2026-10-15T00:00:00Z")), true)
}

// TestPlanHistoryVersionGapBounds covers samples with an assignment but no plan version in force, before the first
// version and in a gap between versions. Each period is bounded by the nearest version transitions, without overlap.
func TestPlanHistoryVersionGapBounds(t *testing.T) {
	pool, ctx := openPool(t)
	_, fpt := historyISPs(t, ctx, pool)
	plan := historyNodeOnPlan(t, ctx, pool, historyNode, fpt, fpt, historyFPTIP)
	mustExec(t, ctx, pool, `UPDATE isp_plans SET advertised_down_mbps=200, advertised_up_mbps=100 WHERE id=$1::uuid`, plan)
	restamp(t, ctx, pool, "node_plan_assignments", "node_id", historyNode, "2026-09-01T00:00:00Z", "2026-09-15T00:00:00Z")
	restamp(t, ctx, pool, "isp_plan_versions", "plan_id", plan, "2026-10-05T00:00:00Z", "2026-10-15T00:00:00Z")
	// Close the 100 Mbps version early, leaving no version in force from October 10 to 15.
	mustExec(t, ctx, pool, `UPDATE isp_plan_versions SET valid_to='2026-10-10T00:00:00Z' WHERE id=$1`,
		historyIDs(t, ctx, pool, "isp_plan_versions", "plan_id", plan)[0])
	for i, at := range []string{"2026-10-02T10:00:00Z", "2026-10-03T10:00:00Z", "2026-10-12T10:00:00Z", "2026-10-20T10:00:00Z"} {
		historySample(t, ctx, pool, 8301+i, historyNode, at, historyFPTIP)
	}
	row := rowFor(t, octoberReport(t, ctx, pool, ""), &fpt, historyNode)
	want := []struct {
		quality, from, to string
		tests             int
	}{
		{"unknown_history", "2026-10-01T00:00:00Z", "2026-10-05T00:00:00Z", 2},
		{"unknown_history", "2026-10-10T00:00:00Z", "2026-10-15T00:00:00Z", 1},
		{"matched", "2026-10-15T00:00:00Z", "2026-11-01T00:00:00Z", 1},
	}
	wantEqual(t, "tests", row.Tests, 4)
	wantEqual(t, "unmatched tests", row.UnmatchedTests, 3)
	wantEqual(t, "periods", len(row.PlanPeriods), len(want))
	for i, w := range want {
		p := row.PlanPeriods[i]
		label := "period from " + w.from
		wantEqual(t, label+" quality", p.Quality, w.quality)
		wantEqual(t, label+" tests", p.Tests, w.tests)
		wantTime(t, label+" effective from", p.EffectiveFrom, w.from)
		wantTime(t, label+" effective to", p.EffectiveTo, w.to)
	}
	last := row.PlanPeriods[2]
	wantMatched(t, "200 Mbps version", last.Quality, last.PlanDownPct, last.PlanUpPct, 40, 50)
}

func TestPlanHistoryProviderMismatch(t *testing.T) {
	pool, ctx := openPool(t)
	viettel, fpt := historyISPs(t, ctx, pool)
	historyNodeOnPlan(t, ctx, pool, mismatchNode, fpt, viettel, historyVNIP)
	backdatePlanFixture(t, ctx, pool, mismatchNode)
	historySample(t, ctx, pool, 5001, mismatchNode, "2026-10-03T10:00:00Z", historyVNIP)
	historySample(t, ctx, pool, 5002, mismatchNode, "2026-10-04T10:00:00Z", historyVNIP)
	row := rowFor(t, octoberReport(t, ctx, pool, viettel), &viettel, mismatchNode)
	wantEqual(t, "periods", len(row.PlanPeriods), 1)
	p := row.PlanPeriods[0]
	wantEqual(t, "quality", p.Quality, "isp_mismatch")
	wantEqual(t, "coverage", row.PlanCoverage, "none")
	wantEqual(t, "unmatched tests", row.UnmatchedTests, 2)
	wantEqual(t, "no plan values", p.Plan == nil && p.PlanDown == nil && p.PlanDownPct == nil && p.PlanUpPct == nil, true)
	wantEqual(t, "no legacy plan", row.Plan == nil && row.DeliveredPct == nil, true)
	wantFloat(t, "expected target kept separate", p.ExpectedDownPct, 80.0/300*100)
}

func TestPlanHistorySingleMatchedIntervalKeepsLegacyFields(t *testing.T) {
	pool, ctx := openPool(t)
	_, fpt := historyISPs(t, ctx, pool)
	historyNodeOnPlan(t, ctx, pool, singleNode, fpt, fpt, historyFPTIP)
	backdatePlanFixture(t, ctx, pool, singleNode)
	historySample(t, ctx, pool, 6001, singleNode, "2026-10-03T10:00:00Z", historyFPTIP)
	reportResult(t, ctx, pool, 6002, singleNode, "2026-10-04T09:00:00Z", "failed", nil, "", nil)
	historySample(t, ctx, pool, 6003, singleNode, "2026-10-04T10:00:00Z", historyFPTIP)
	row := rowFor(t, octoberReport(t, ctx, pool, ""), &fpt, singleNode)
	wantEqual(t, "legacy plan", planName(row.Plan), "History "+singleNode)
	wantFloat(t, "legacy advertised down", row.AdvertisedDown, 100)
	wantFloat(t, "legacy advertised up", row.AdvertisedUp, 50)
	wantFloat(t, "legacy delivered percent", row.DeliveredPct, 80)
	wantEqual(t, "coverage", row.PlanCoverage, "complete")
	wantEqual(t, "periods", len(row.PlanPeriods), 1)
	wantEqual(t, "period tests", row.PlanPeriods[0].Tests, 3)
	wantEqual(t, "period failures", row.PlanPeriods[0].Failures, 1)
}

func TestPlanHistoryMismatchDropsInheritedTargetKeepsExplicitDirection(t *testing.T) {
	pool, ctx := openPool(t)
	viettel, fpt := historyISPs(t, ctx, pool)
	plan := historyNodeOnPlan(t, ctx, pool, mismatchNode, fpt, viettel, historyVNIP)
	// Download inherits the plan default; upload is an explicitly set target.
	mustExec(t, ctx, pool, `UPDATE nodes SET expected_down_mbps=100, expected_down_isp_default=true, expected_up_mbps=100, expected_up_isp_default=false WHERE id=$1::uuid`, mismatchNode)
	restamp(t, ctx, pool, "node_plan_assignments", "node_id", mismatchNode, "2026-08-01T00:00:00Z", "2026-08-15T00:00:00Z", "2026-09-01T00:00:00Z")
	restamp(t, ctx, pool, "isp_plan_versions", "plan_id", plan, "2026-09-01T00:00:00Z")
	wantEqual(t, "open assignment mixes inherited and explicit targets", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM node_plan_assignments WHERE node_id=$1::uuid AND valid_to IS NULL AND expected_down_isp_default AND NOT expected_up_isp_default`, mismatchNode), 1)
	historySample(t, ctx, pool, 7101, mismatchNode, "2026-10-03T10:00:00Z", historyVNIP)
	historySample(t, ctx, pool, 7102, mismatchNode, "2026-10-04T10:00:00Z", historyVNIP)
	row := rowFor(t, octoberReport(t, ctx, pool, viettel), &viettel, mismatchNode)
	wantEqual(t, "periods", len(row.PlanPeriods), 1)
	p := row.PlanPeriods[0]
	wantEqual(t, "quality", p.Quality, "isp_mismatch")
	wantEqual(t, "period tests", p.Tests, 2)
	wantEqual(t, "no plan values", p.Plan == nil && p.PlanDown == nil && p.PlanUp == nil && p.PlanDownPct == nil && p.PlanUpPct == nil, true)
	wantEqual(t, "inherited download target absent", p.ExpectedDown == nil, true)
	wantEqual(t, "inherited download percent absent", p.ExpectedDownPct == nil, true)
	wantFloat(t, "explicit upload target kept", p.ExpectedUp, 100)
	wantFloat(t, "explicit upload percent kept", p.ExpectedUpPct, 50)
}

func TestPlanHistoryISPReturnSplitsSampleRuns(t *testing.T) {
	pool, ctx := openPool(t)
	viettel, fpt := historyISPs(t, ctx, pool)
	historyNodeOnPlan(t, ctx, pool, historyNode, fpt, fpt, historyFPTIP)
	backdatePlanFixture(t, ctx, pool, historyNode)
	samples := []struct {
		id  int
		at  string
		isp string
	}{
		{7201, "2026-10-03T10:00:00Z", fpt},
		{7202, "2026-10-05T10:00:00Z", fpt},
		{7203, "2026-10-10T10:00:00Z", viettel},
		{7204, "2026-10-12T10:00:00Z", viettel},
		{7205, "2026-10-18T10:00:00Z", fpt},
		{7206, "2026-10-20T10:00:00Z", fpt},
	}
	for _, s := range samples {
		historySample(t, ctx, pool, s.id, historyNode, s.at, historyFPTIP)
		mustExec(t, ctx, pool, `UPDATE results SET isp_id=$3::uuid WHERE node_id=$1::uuid AND ts=$2`, historyNode, mustTime(t, s.at), s.isp)
	}
	wantEqual(t, "samples associated with A", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM results WHERE node_id=$1::uuid AND isp_id=$2::uuid`, historyNode, fpt), 4)
	wantEqual(t, "samples associated with B", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM results WHERE node_id=$1::uuid AND isp_id=$2::uuid`, historyNode, viettel), 2)
	wantEqual(t, "one assignment for the month", len(historyIDs(t, ctx, pool, "node_plan_assignments", "node_id", historyNode)), 2)
	checkReturnRuns(t, "filtered", rowFor(t, octoberReport(t, ctx, pool, fpt), &fpt, historyNode))
	all := octoberReport(t, ctx, pool, "")
	checkReturnRuns(t, "all ISPs", rowFor(t, all, &fpt, historyNode))
	other := rowFor(t, all, &viettel, historyNode)
	wantEqual(t, "B tests", other.Tests, 2)
	wantEqual(t, "B periods", len(other.PlanPeriods), 1)
	wantEqual(t, "B quality", other.PlanPeriods[0].Quality, "isp_mismatch")
	wantEqual(t, "B period tests", other.PlanPeriods[0].Tests, 2)
}

// checkReturnRuns asserts ISP A's samples around a B interlude form two matched, non-overlapping runs.
func checkReturnRuns(t *testing.T, label string, row report.Row) {
	t.Helper()
	wantEqual(t, label+" tests", row.Tests, 4)
	wantEqual(t, label+" unmatched tests", row.UnmatchedTests, 0)
	wantEqual(t, label+" coverage", row.PlanCoverage, "complete")
	wantEqual(t, label+" periods", len(row.PlanPeriods), 2)
	first, second := row.PlanPeriods[0], row.PlanPeriods[1]
	wantMatched(t, label+" first run", first.Quality, first.PlanDownPct, first.PlanUpPct, 80, 100)
	wantMatched(t, label+" second run", second.Quality, second.PlanDownPct, second.PlanUpPct, 80, 100)
	wantEqual(t, label+" first run tests", first.Tests, 2)
	wantEqual(t, label+" second run tests", second.Tests, 2)
	wantEqual(t, label+" counts preserved", first.Tests+second.Tests, row.Tests)
	wantEqual(t, label+" same assignment", first.AssignmentVersion != nil && second.AssignmentVersion != nil && *first.AssignmentVersion == *second.AssignmentVersion, true)
	wantEqual(t, label+" same plan version", first.PlanVersion != nil && second.PlanVersion != nil && *first.PlanVersion == *second.PlanVersion, true)
	wantEqual(t, label+" first run start", first.FirstSample.Equal(mustTime(t, "2026-10-03T10:00:00Z")), true)
	wantEqual(t, label+" first run end", first.LastSample.Equal(mustTime(t, "2026-10-05T10:00:00Z")), true)
	wantEqual(t, label+" second run start", second.FirstSample.Equal(mustTime(t, "2026-10-18T10:00:00Z")), true)
	wantEqual(t, label+" second run end", second.LastSample.Equal(mustTime(t, "2026-10-20T10:00:00Z")), true)
	wantEqual(t, label+" runs do not overlap", first.LastSample.Before(second.FirstSample), true)
	wantEqual(t, label+" first run ends before B", first.EffectiveTo != nil && !first.EffectiveTo.After(mustTime(t, "2026-10-10T10:00:00Z")), true)
	wantEqual(t, label+" second run starts after B", second.EffectiveFrom != nil && !second.EffectiveFrom.Before(mustTime(t, "2026-10-12T10:00:00Z")), true)
}

func TestPlanHistoryTriggersRecordAssignments(t *testing.T) {
	pool, ctx := openPool(t)
	_, fpt := historyISPs(t, ctx, pool)
	historyNodeOnPlan(t, ctx, pool, triggerNode, fpt, fpt, historyFPTIP)
	wantEqual(t, "insert and plan edit", len(historyIDs(t, ctx, pool, "node_plan_assignments", "node_id", triggerNode)), 2)
	wantContiguous(t, ctx, pool, "node_plan_assignments", "node_id", triggerNode)
	execInTx(t, ctx, pool, coalesceNode,
		`INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1::uuid,'coalesce-node',300,100)`,
		`UPDATE nodes SET expected_down_mbps=250 WHERE id=$1::uuid`)
	wantEqual(t, "one transaction, one assignment", len(historyIDs(t, ctx, pool, "node_plan_assignments", "node_id", coalesceNode)), 1)
	wantEqual(t, "assignment holds the last edit", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM node_plan_assignments WHERE node_id=$1::uuid AND valid_to IS NULL AND expected_down_mbps=250`, coalesceNode), 1)
}

func TestPlanHistoryTriggersRecordPlanVersions(t *testing.T) {
	pool, ctx := openPool(t)
	_, fpt := historyISPs(t, ctx, pool)
	plan := historyPlan(t, ctx, pool, fpt, "Versioned plan")
	wantEqual(t, "plan insert", len(historyIDs(t, ctx, pool, "isp_plan_versions", "plan_id", plan)), 1)
	execInTx(t, ctx, pool, plan,
		`UPDATE isp_plans SET advertised_down_mbps=120 WHERE id=$1::uuid`,
		`UPDATE isp_plans SET advertised_down_mbps=130 WHERE id=$1::uuid`)
	wantEqual(t, "edits in one transaction coalesce", len(historyIDs(t, ctx, pool, "isp_plan_versions", "plan_id", plan)), 2)
	wantContiguous(t, ctx, pool, "isp_plan_versions", "plan_id", plan)
	wantEqual(t, "open version holds the last edit", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM isp_plan_versions WHERE plan_id=$1::uuid AND valid_to IS NULL AND advertised_down_mbps=130`, plan), 1)
	mustExec(t, ctx, pool, `DELETE FROM isp_plans WHERE id=$1::uuid`, plan)
	wantEqual(t, "delete closes the open version", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM isp_plan_versions WHERE plan_id=$1::uuid AND valid_to IS NULL`, plan), 0)
	wantEqual(t, "delete keeps history", len(historyIDs(t, ctx, pool, "isp_plan_versions", "plan_id", plan)), 2)
}

// TestPlanHistorySameInstantISPSwitchLeavesBoundsUnknown covers A -> B at one shared timestamp, then B -> A later.
// Result id order owns the tie; the tie's adjoining bounds are null while the ordinary B -> A boundary is kept.
func TestPlanHistorySameInstantISPSwitchLeavesBoundsUnknown(t *testing.T) {
	pool, ctx := openPool(t)
	viettel, fpt := historyISPs(t, ctx, pool)
	historyNodeOnPlan(t, ctx, pool, historyNode, fpt, fpt, historyFPTIP)
	backdatePlanFixture(t, ctx, pool, historyNode)
	samples := []struct {
		id  int
		at  string
		isp string
	}{
		{7301, "2026-10-03T10:00:00Z", fpt},
		{7302, "2026-10-05T10:00:00Z", fpt},
		{7303, "2026-10-05T10:00:00Z", viettel},
		{7304, "2026-10-12T10:00:00Z", viettel},
		{7305, "2026-10-18T10:00:00Z", fpt},
		{7306, "2026-10-20T10:00:00Z", fpt},
	}
	for _, s := range samples {
		historySample(t, ctx, pool, s.id, historyNode, s.at, historyFPTIP)
		mustExec(t, ctx, pool, `UPDATE results SET isp_id=$3::uuid WHERE node_id=$1::uuid AND id=$2::uuid`, historyNode, historyResultID(s.id), s.isp)
	}
	wantEqual(t, "samples associated with A", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM results WHERE node_id=$1::uuid AND isp_id=$2::uuid`, historyNode, fpt), 4)
	wantEqual(t, "samples associated with B", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM results WHERE node_id=$1::uuid AND isp_id=$2::uuid`, historyNode, viettel), 2)
	wantEqual(t, "samples sharing the switch instant", countRows(t, ctx, pool,
		`SELECT count(*)::int FROM results WHERE node_id=$1::uuid AND ts=$2`, historyNode, mustTime(t, "2026-10-05T10:00:00Z")), 2)
	checkTieRuns(t, "filtered", rowFor(t, octoberReport(t, ctx, pool, fpt), &fpt, historyNode))
	all := octoberReport(t, ctx, pool, "")
	fptRow, viettelRow := rowFor(t, all, &fpt, historyNode), rowFor(t, all, &viettel, historyNode)
	checkTieRuns(t, "all ISPs", fptRow)
	checkTieOther(t, "all ISPs", viettelRow)
	sub := all
	sub.Rows = []report.Row{fptRow, viettelRow}
	evidence, err := report.EvidenceCSV(sub)
	checkTieExport(t, "evidence", evidence, err)
	periods, err := report.PlanPeriodsCSV(sub)
	checkTieExport(t, "periods", periods, err)
	checkTieOther(t, "filtered", rowFor(t, octoberReport(t, ctx, pool, viettel), &viettel, historyNode))
}

// checkTieExport asserts an export of rows [A, B] keeps both tied sides blank, ordinary bounds intact and
// group records clamped to the month.
func checkTieExport(t *testing.T, label string, data []byte, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s export: %v", label, err)
	}
	recs, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil || len(recs) == 0 {
		t.Fatalf("%s parse: %v (%d records)", label, err, len(recs))
	}
	col := map[string]int{}
	for i, h := range recs[0] {
		col[strings.TrimPrefix(h, "\ufeff")] = i
	}
	bounds := map[string][2]string{}
	for _, rec := range recs[1:] {
		b := [2]string{rec[col["effective_from_utc"]], rec[col["effective_to_utc"]]}
		if rec[col["scope"]] == report.ExportScopeGroup {
			wantEqual(t, label+" group month bounds kept", b[0] != "" && b[1] != "", true)
			continue
		}
		bounds[rec[col["group"]]+"/"+rec[col["period"]]] = b
	}
	wantEqual(t, label+" period records", len(bounds), 3)
	wantEqual(t, label+" A first run ordinary start kept", bounds["1/1"][0] != "", true)
	wantEqual(t, label+" A first run tied end blank", bounds["1/1"][1], "")
	wantEqual(t, label+" A second run ordinary start", strings.HasPrefix(bounds["1/2"][0], "2026-10-18"), true)
	wantEqual(t, label+" A second run ordinary end kept", bounds["1/2"][1] != "", true)
	wantEqual(t, label+" B tied start blank", bounds["2/1"][0], "")
	wantEqual(t, label+" B ordinary end at A's return", strings.HasPrefix(bounds["2/1"][1], "2026-10-18"), true)
}

// checkTieRuns asserts ISP A keeps both runs and counts, with only the same-instant end unknown.
func checkTieRuns(t *testing.T, label string, row report.Row) {
	t.Helper()
	wantEqual(t, label+" tests", row.Tests, 4)
	wantEqual(t, label+" unmatched tests", row.UnmatchedTests, 0)
	wantEqual(t, label+" coverage", row.PlanCoverage, "complete")
	wantEqual(t, label+" periods", len(row.PlanPeriods), 2)
	first, second := row.PlanPeriods[0], row.PlanPeriods[1]
	wantMatched(t, label+" first run", first.Quality, first.PlanDownPct, first.PlanUpPct, 80, 100)
	wantMatched(t, label+" second run", second.Quality, second.PlanDownPct, second.PlanUpPct, 80, 100)
	wantEqual(t, label+" first run tests", first.Tests, 2)
	wantEqual(t, label+" second run tests", second.Tests, 2)
	wantEqual(t, label+" counts preserved", first.Tests+second.Tests, row.Tests)
	wantEqual(t, label+" first run start", first.FirstSample.Equal(mustTime(t, "2026-10-03T10:00:00Z")), true)
	wantEqual(t, label+" first run owns its tied sample", first.LastSample.Equal(mustTime(t, "2026-10-05T10:00:00Z")), true)
	wantEqual(t, label+" second run start", second.FirstSample.Equal(mustTime(t, "2026-10-18T10:00:00Z")), true)
	wantEqual(t, label+" second run end", second.LastSample.Equal(mustTime(t, "2026-10-20T10:00:00Z")), true)
	wantEqual(t, label+" first run ordinary start kept", first.EffectiveFrom != nil && !first.EffectiveFrom.After(first.FirstSample), true)
	wantEqual(t, label+" first run end unknown at tie", first.EffectiveTo == nil, true)
	wantTime(t, label+" second run ordinary start", second.EffectiveFrom, "2026-10-18T10:00:00Z")
	wantEqual(t, label+" second run ordinary end kept", second.EffectiveTo != nil && second.EffectiveTo.After(second.LastSample), true)
}

// checkTieOther asserts ISP B keeps its samples, with only the same-instant start unknown.
func checkTieOther(t *testing.T, label string, row report.Row) {
	t.Helper()
	wantEqual(t, label+" B tests", row.Tests, 2)
	wantEqual(t, label+" B periods", len(row.PlanPeriods), 1)
	p := row.PlanPeriods[0]
	wantEqual(t, label+" B quality", p.Quality, "isp_mismatch")
	wantEqual(t, label+" B period tests", p.Tests, 2)
	wantEqual(t, label+" B owns its tied sample", p.FirstSample.Equal(mustTime(t, "2026-10-05T10:00:00Z")), true)
	wantEqual(t, label+" B last sample", p.LastSample.Equal(mustTime(t, "2026-10-12T10:00:00Z")), true)
	wantEqual(t, label+" B start unknown at tie", p.EffectiveFrom == nil, true)
	wantTime(t, label+" B ordinary end at A's return", p.EffectiveTo, "2026-10-18T10:00:00Z")
}

// historyNodeOnPlan creates a node measured on ip, owned by ipISP, since 2026-09-20 and assigns it a new
// 100/50 Mbps plan of planISP. It returns the plan id.
func historyNodeOnPlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node, planISP, ipISP, ip string) string {
	t.Helper()
	reportNode(t, ctx, pool, node, "history-"+node)
	reportIP(t, ctx, pool, ip, ipISP)
	reportHistory(t, ctx, pool, node, "2026-09-20T00:00:00Z", nil, ip, nil, ipISP)
	plan := historyPlan(t, ctx, pool, planISP, "History "+node)
	mustExec(t, ctx, pool, `UPDATE nodes SET isp_plan_id=$2::uuid WHERE id=$1::uuid`, node, plan)
	return plan
}

// historyResultID is the deterministic result UUID historySample stores for id.
func historyResultID(id int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", id) }

// historySample stores a successful 80 Mbps down, 50 Mbps up sample measured on ip.
func historySample(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id int, node, at, ip string) {
	t.Helper()
	reportResult(t, ctx, pool, id, node, at, "ok", ip, ip, 80.0)
}

// backdatePlanFixture places a fixture node's history (insert, then plan assignment) and its plan's single
// version before October 2026, as if they had been recorded then.
func backdatePlanFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) {
	t.Helper()
	restamp(t, ctx, pool, "node_plan_assignments", "node_id", node, "2026-08-01T00:00:00Z", "2026-09-01T00:00:00Z")
	restamp(t, ctx, pool, "isp_plan_versions", "plan_id", nodePlan(t, ctx, pool, node), "2026-09-01T00:00:00Z")
}

func nodePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node string) string {
	t.Helper()
	var plan string
	if err := pool.QueryRow(ctx, `SELECT isp_plan_id::text FROM nodes WHERE id=$1::uuid`, node).Scan(&plan); err != nil {
		t.Fatal("node plan lookup failed")
	}
	return plan
}

// restamp gives the recorded versions of one owner fixed, contiguous bounds, oldest first. The last stays open.
// Oldest rows move first, so no two versions of the owner overlap at any point.
func restamp(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, owner, id string, from ...string) {
	t.Helper()
	ids := historyIDs(t, ctx, pool, table, owner, id)
	if len(ids) != len(from) {
		t.Fatalf("%s has %d versions, want %d", table, len(ids), len(from))
	}
	for i, version := range ids {
		var to any
		if i+1 < len(from) {
			to = from[i+1]
		}
		mustExec(t, ctx, pool, `UPDATE `+table+` SET valid_from=$2::timestamptz, valid_to=$3::timestamptz WHERE id=$1`, version, from[i], to)
	}
}

func historyIDs(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, owner, id string) []int64 {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT id FROM `+table+` WHERE `+owner+` = $1::uuid ORDER BY valid_from, id`, id)
	if err != nil {
		t.Fatal("history query failed")
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal("history scan failed")
	}
	return ids
}

// wantContiguous asserts that each closed version ends where the next begins and exactly one stays open.
func wantContiguous(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table, owner, id string) {
	t.Helper()
	n := len(historyIDs(t, ctx, pool, table, owner, id))
	links := countRows(t, ctx, pool, `SELECT count(*)::int FROM `+table+` o JOIN `+table+` n ON n.`+owner+` = o.`+owner+
		` AND n.valid_from = o.valid_to WHERE o.`+owner+` = $1::uuid`, id)
	open := countRows(t, ctx, pool, `SELECT count(*)::int FROM `+table+` WHERE `+owner+` = $1::uuid AND valid_to IS NULL`, id)
	if links != n-1 || open != 1 {
		t.Fatalf("%s history not contiguous: %d versions, %d links, %d open", table, n, links, open)
	}
}

func countRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatal("count query failed")
	}
	return n
}

// execInTx runs every query with arg in one transaction, so triggers see a single transaction time.
func execInTx(t *testing.T, ctx context.Context, pool *pgxpool.Pool, arg string, queries ...string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin failed")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, query := range queries {
		if _, err := tx.Exec(ctx, query, arg); err != nil {
			t.Fatal("transaction fixture failed")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("commit failed")
	}
}

func wantEqual[T comparable](t *testing.T, label string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v want %v", label, got, want)
	}
}

func wantFloat(t *testing.T, label string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: missing, want %v", label, want)
	}
	if math.Abs(*got-want) > 1e-9 {
		t.Fatalf("%s: got %v want %v", label, *got, want)
	}
}

// wantMatched asserts a matched period and its plan percentages for download and upload.
func wantMatched(t *testing.T, label, quality string, down, up *float64, wantDown, wantUp float64) {
	t.Helper()
	wantEqual(t, label+" quality", quality, "matched")
	wantFloat(t, label+" download percent", down, wantDown)
	wantFloat(t, label+" upload percent", up, wantUp)
}

func wantTime(t *testing.T, label string, got *time.Time, want string) {
	t.Helper()
	if got == nil || !got.Equal(mustTime(t, want)) {
		t.Fatalf("%s: got %v want %s", label, got, want)
	}
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal("fixture time invalid")
	}
	return at
}

func planName(plan *string) string {
	if plan == nil {
		return ""
	}
	return *plan
}
