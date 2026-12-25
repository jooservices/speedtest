package report

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// AC3 fixture: one ISP and node group of 12 tests with 1 failure, split into a matched and an unmatched plan
// period with separate targets. Every identifying value is synthetic and carries a private marker.

func ac3F(v float64) *float64 { return &v }
func ac3B(v bool) *bool       { return &v }
func ac3I(v int64) *int64     { return &v }
func ac3S(v string) *string   { return &v }

func ac3T(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ac3TP(s string) *time.Time {
	t := ac3T(s)
	return &t
}

// TestPDFRangeTieAndOrdinary checks that only same-instant tied sides render as unknown in the PDF, while
// ordinary bounds keep their clamped times and an out-of-window range still renders as open.
func TestPDFRangeTieAndOrdinary(t *testing.T) {
	tieFrom := ac3Unmatched()
	tieFrom.EffectiveFrom, tieFrom.EffectiveTo, tieFrom.tieFrom = nil, ac3TP("2026-10-20T00:00:00Z"), true
	tieTo := ac3Unmatched()
	tieTo.tieTo = true
	both := ac3Unmatched()
	both.EffectiveFrom, both.tieFrom, both.tieTo = nil, true, true
	outside := ac3Unmatched()
	outside.EffectiveFrom, outside.EffectiveTo = ac3TP("2026-12-01T00:00:00Z"), ac3TP("2026-12-05T00:00:00Z")
	for name, c := range map[string]struct {
		p    PlanPeriod
		want string
	}{
		"ordinary clamped": {ac3Matched(), "2026-10-01 00:00 - 2026-10-20 00:00"},
		"ordinary open to": {ac3Unmatched(), "2026-10-20 00:00 - 2026-11-01 00:00"},
		"outside window":   {outside, "open / mở - open / mở"},
		"tie from":         {tieFrom, "unknown / không rõ - 2026-10-20 00:00"},
		"tie to":           {tieTo, "2026-10-20 00:00 - unknown / không rõ"},
		"tie both":         {both, "unknown / không rõ - unknown / không rõ"},
	} {
		if got := periodExportRecord(ac3Report(), 1, 1, ac3Row(), c.p).pdfValues()[1]; got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func ac3Report() Report {
	return Report{Month: "2026-10", From: ac3T("2026-10-01T00:00:00Z"), To: ac3T("2026-11-01T00:00:00Z"),
		Engine: "primary", Generated: ac3T("2026-11-02T03:04:05Z"), Timezone: "UTC",
		PlanHistory: "privatemarker history 192.0.2.77", Rows: []Row{ac3Row()}}
}

func ac3Row() Row {
	return Row{ISPID: ac3S("privatemarker-isp-id-5f1c"), ISP: "+PrivateMarker ISP 192.0.2.77", ASN: 64512,
		NodeID: "privatemarker-node-id-77aa", Node: "=privatemarker-node", Plan: ac3S("@privatemarker-plan"),
		AdvertisedDown: ac3F(100), AdvertisedUp: ac3F(40), Tests: 12, Failures: 1,
		AvgDown: ac3F(73.337), P95Down: ac3F(96.004), AvgUp: ac3F(31.666), P95Up: ac3F(39.001), WorstHours: []int{3},
		PlanCoverage: "PrivateMarker", UnmatchedTests: 4, PlanPeriods: []PlanPeriod{ac3Matched(), ac3Unmatched()}}
}

// ac3Matched starts before the month, so its bound must be clamped to the month start.
func ac3Matched() PlanPeriod {
	return PlanPeriod{Quality: QualityMatched, Engine: "primary", AssignmentVersion: ac3I(90001), PlanVersion: ac3I(90002),
		EffectiveFrom: ac3TP("2026-09-01T00:00:00Z"), EffectiveTo: ac3TP("2026-10-20T00:00:00Z"),
		FirstSample: ac3T("2026-10-03T04:05:06Z"), LastSample: ac3T("2026-10-19T21:22:23Z"),
		Plan: ac3S("@privatemarker-plan"), PlanDown: ac3F(100), PlanUp: ac3F(40),
		ExpectedDown: ac3F(100), ExpectedUp: ac3F(40), ExpectedDownFromPlan: ac3B(true), ExpectedUpFromPlan: ac3B(true),
		Tests: 8, Failures: 1, DownSamples: 7, UpSamples: 6, Servers: 3,
		AvgDown: ac3F(87.456), P95Down: ac3F(96.004), AvgUp: ac3F(38.444), P95Up: ac3F(39.001),
		PlanDownPct: ac3F(87.456), PlanUpPct: ac3F(96.11), ExpectedDownPct: ac3F(87.456), ExpectedUpPct: ac3F(96.11)}
}

// ac3Unmatched has an unknown lower-case quality and engine that the old code pattern let through, and plan
// values the export must never copy. Its expected values are node targets.
func ac3Unmatched() PlanPeriod {
	return PlanPeriod{Quality: "PrivateMarker_quality", Engine: "privatemarker", AssignmentVersion: ac3I(90003),
		EffectiveFrom: ac3TP("2026-10-20T00:00:00Z"),
		FirstSample:   ac3T("2026-10-21T07:08:09Z"), LastSample: ac3T("2026-10-30T10:11:12Z"),
		Plan: ac3S("-privatemarker-unmatched-plan"), PlanDown: ac3F(777.77), PlanUp: ac3F(777.77),
		PlanDownPct: ac3F(777.77), PlanUpPct: ac3F(777.77),
		ExpectedDown: ac3F(50), ExpectedUp: ac3F(20), ExpectedDownFromPlan: ac3B(false), ExpectedUpFromPlan: ac3B(false),
		Tests: 4, Failures: 0, DownSamples: 4, UpSamples: 3, Servers: 2,
		AvgDown: ac3F(45.551), P95Down: ac3F(48.002), AvgUp: ac3F(18), P95Up: ac3F(19.003),
		ExpectedDownPct: ac3F(91.102), ExpectedUpPct: ac3F(90)}
}

var ac3WantGroup = map[string]string{"month": "2026-10", "timezone": "UTC", "scope": ExportScopeGroup, "group": "1", "period": "",
	"quality": "", "engine": "primary", "plan_coverage": "partial",
	"effective_from_utc": "2026-10-01T00:00:00Z", "effective_to_utc": "2026-11-01T00:00:00Z",
	"tests": "12", "failures": "1", "unmatched_plan_tests": "4", "down_samples": "", "up_samples": "", "distinct_servers": "",
	"avg_down_mbps": "73.34", "p95_down_mbps": "96.00", "avg_up_mbps": "31.67", "p95_up_mbps": "39.00",
	"plan_down_mbps": "", "plan_up_mbps": "", "plan_down_percent": "", "expected_down_mbps": "",
	"expected_down_plan_default": "", "explanation": ""}

var ac3WantMatched = map[string]string{"month": "2026-10", "scope": ExportScopePeriod, "group": "1", "period": "1",
	"quality": "matched", "engine": "primary", "plan_coverage": "",
	"effective_from_utc": "2026-10-01T00:00:00Z", "effective_to_utc": "2026-10-20T00:00:00Z",
	"tests": "8", "failures": "1", "unmatched_plan_tests": "", "down_samples": "7", "up_samples": "6", "distinct_servers": "3",
	"avg_down_mbps": "87.46", "avg_up_mbps": "38.44", "plan_down_mbps": "100.00", "plan_up_mbps": "40.00",
	"plan_down_percent": "87.46", "plan_up_percent": "96.11", "expected_down_mbps": "100.00", "expected_up_mbps": "40.00",
	"expected_down_plan_default": "true", "expected_up_plan_default": "true", "explanation": ""}

var ac3WantUnmatched = map[string]string{"month": "2026-10", "scope": ExportScopePeriod, "group": "1", "period": "2",
	"quality": "unknown", "engine": "unknown", "plan_coverage": "",
	"effective_from_utc": "2026-10-20T00:00:00Z", "effective_to_utc": "2026-11-01T00:00:00Z",
	"tests": "4", "failures": "0", "down_samples": "4", "up_samples": "3", "distinct_servers": "2",
	"avg_down_mbps": "45.55", "avg_up_mbps": "18.00", "plan_down_mbps": "", "plan_up_mbps": "",
	"plan_down_percent": "", "plan_up_percent": "", "expected_down_mbps": "50.00", "expected_up_mbps": "20.00",
	"expected_down_plan_default": "false", "expected_up_plan_default": "false",
	"expected_down_percent": "91.10", "expected_up_percent": "90.00", "explanation": unmatchedPlanNote}

// ac3Secrets are fixture values that must never reach the shareable export, compared in lower case.
var ac3Secrets = []string{"privatemarker", "192.0.2.77", "64512", "9000", "5f1c", "77aa", "04:05:06", "21:22:23",
	"07:08:09", "10:11:12", "03:04:05", "777.77", "history"}

var ac3Closed = map[string]map[string]bool{
	"month":    {"2026-10": true},
	"timezone": {"UTC": true},
	"scope":    {ExportScopeGroup: true, ExportScopePeriod: true},
	"quality": {"": true, QualityMatched: true, QualityNoPlan: true, QualityISPMismatch: true,
		QualityUnknownHistory: true, QualityUnknownISP: true, "unknown": true},
	"engine":                     {"primary": true, "ookla": true, "librespeed": true, "unknown": true},
	"plan_coverage":              {"": true, "complete": true, "partial": true, "none": true, "no_samples": true},
	"expected_down_plan_default": {"": true, "true": true, "false": true},
	"expected_up_plan_default":   {"": true, "true": true, "false": true},
	"explanation":                {"": true, unmatchedPlanNote: true},
}

// ac3Decimal accepts a count or a value rounded to two decimals, nothing else.
var ac3Decimal = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]{2})?$`)

type ac3Table struct {
	header []string
	idx    map[string]int
	rows   [][]string
}

func ac3Render(t *testing.T, render func(Report) ([]byte, error), r Report) ac3Table {
	t.Helper()
	data, err := render(r)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil || len(recs) == 0 {
		t.Fatalf("csv: %v", err)
	}
	tab := ac3Table{header: recs[0], idx: map[string]int{}, rows: recs[1:]}
	for i, h := range recs[0] {
		tab.idx[h] = i
	}
	return tab
}

func (a ac3Table) cell(t *testing.T, row int, col string) string {
	t.Helper()
	i, ok := a.idx[col]
	if !ok || row >= len(a.rows) {
		t.Fatalf("no cell %s in row %d", col, row)
	}
	return a.rows[row][i]
}

func (a ac3Table) expect(t *testing.T, row int, want map[string]string) {
	t.Helper()
	for col, v := range want {
		if got := a.cell(t, row, col); got != v {
			t.Errorf("row %d %s = %q, want %q", row, col, got, v)
		}
	}
}

func ac3Atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("not a count: %q", s)
	}
	return n
}

func TestAC3EvidenceRecords(t *testing.T) {
	ev := ac3Render(t, EvidenceCSV, ac3Report())
	if len(ev.rows) != 3 {
		t.Fatalf("records %d, want 1 group and 2 periods", len(ev.rows))
	}
	for i, want := range []map[string]string{ac3WantGroup, ac3WantMatched, ac3WantUnmatched} {
		ev.expect(t, i, want)
	}
}

func TestAC3ScopesDoNotDoubleCount(t *testing.T) {
	ev := ac3Render(t, EvidenceCSV, ac3Report())
	sums := map[string][2]int{}
	for i := range ev.rows {
		scope := ev.cell(t, i, "scope")
		s := sums[scope]
		s[0] += ac3Atoi(t, ev.cell(t, i, "tests"))
		s[1] += ac3Atoi(t, ev.cell(t, i, "failures"))
		sums[scope] = s
	}
	want := [2]int{12, 1}
	if len(sums) != 2 || sums[ExportScopeGroup] != want || sums[ExportScopePeriod] != want {
		t.Fatalf("tests/failures by scope %v, want %v in each scope", sums, want)
	}
}

type ac3JSONPeriod struct {
	Tests       int      `json:"tests"`
	Failures    int      `json:"failures"`
	DownSamples int      `json:"downSamples"`
	UpSamples   int      `json:"upSamples"`
	AvgDown     *float64 `json:"avgDownMbps"`
	AvgUp       *float64 `json:"avgUpMbps"`
}

type ac3JSONRow struct {
	Tests     int             `json:"tests"`
	Failures  int             `json:"failures"`
	Unmatched int             `json:"unmatchedPlanTests"`
	AvgDown   *float64        `json:"avgDownMbps"`
	Periods   []ac3JSONPeriod `json:"planPeriods"`
}

func ac3JSONPeriodCells(p ac3JSONPeriod) map[string]string {
	return map[string]string{"tests": strconv.Itoa(p.Tests), "failures": strconv.Itoa(p.Failures),
		"down_samples": strconv.Itoa(p.DownSamples), "up_samples": strconv.Itoa(p.UpSamples),
		"avg_down_mbps": num(p.AvgDown), "avg_up_mbps": num(p.AvgUp)}
}

func TestAC3JSONMatchesEvidence(t *testing.T) {
	r := ac3Report()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Month string       `json:"month"`
		Rows  []ac3JSONRow `json:"rows"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Rows) != 1 {
		t.Fatalf("json %v rows %d", err, len(doc.Rows))
	}
	ev := ac3Render(t, EvidenceCSV, r)
	row := doc.Rows[0]
	ev.expect(t, 0, map[string]string{"month": doc.Month, "tests": strconv.Itoa(row.Tests), "failures": strconv.Itoa(row.Failures),
		"unmatched_plan_tests": strconv.Itoa(row.Unmatched), "avg_down_mbps": num(row.AvgDown)})
	tests, failures := 0, 0
	for i, p := range row.Periods {
		tests, failures = tests+p.Tests, failures+p.Failures
		ev.expect(t, i+1, ac3JSONPeriodCells(p))
	}
	if row.Tests != 12 || row.Failures != 1 || tests != row.Tests || failures != row.Failures {
		t.Fatalf("json group %d/%d, periods %d/%d", row.Tests, row.Failures, tests, failures)
	}
}

func TestAC3MainCSVParity(t *testing.T) {
	tab := ac3Render(t, CSV, ac3Report())
	if len(tab.rows) != 1 {
		t.Fatalf("main CSV rows %d, want one unsplit group", len(tab.rows))
	}
	tab.expect(t, 0, map[string]string{"month": "2026-10", "timezone": "UTC", "tests": "12", "failures": "1",
		"matched_plan_tests": "8", "unmatched_plan_tests": "4", "plan_periods": "2",
		"avg_down_mbps": "73.34", "p95_down_mbps": "96.00", "avg_up_mbps": "31.67", "p95_up_mbps": "39.00",
		"isp": "'+PrivateMarker ISP 192.0.2.77", "node": "'=privatemarker-node", "plan": "'@privatemarker-plan"})
}

func TestAC3OwnerPeriodsCSV(t *testing.T) {
	r := ac3Report()
	ev := ac3Render(t, EvidenceCSV, r)
	own := ac3Render(t, PlanPeriodsCSV, r)
	if len(own.rows) != len(ev.rows) || strings.Join(own.header[:len(evidenceHeader)], ",") != strings.Join(evidenceHeader, ",") {
		t.Fatalf("owner header %v rows %d", own.header, len(own.rows))
	}
	for i := range ev.rows {
		if strings.Join(own.rows[i][:len(evidenceHeader)], "|") != strings.Join(ev.rows[i], "|") {
			t.Errorf("row %d: owner and evidence values differ", i)
		}
	}
	own.expect(t, 0, map[string]string{"isp": "'+PrivateMarker ISP 192.0.2.77", "node": "'=privatemarker-node", "asn": "64512", "plan": ""})
	own.expect(t, 1, map[string]string{"plan": "'@privatemarker-plan", "first_sample_utc": "2026-10-03T04:05:06Z",
		"assignment_version": "90001", "plan_version": "90002"})
	own.expect(t, 2, map[string]string{"plan": "", "plan_down_mbps": "", "plan_up_percent": "", "expected_down_mbps": "50.00"})
	data, err := PlanPeriodsCSV(r)
	if err != nil || bytes.Contains(data, []byte("777.77")) || bytes.Contains(data, []byte("unmatched-plan")) {
		t.Fatalf("unmatched period gained a plan: %v", err)
	}
}

// TestAC3PDFParity reads the rendered PDF through pdfHasText, not the render inputs.
func TestAC3PDFParity(t *testing.T) {
	pdf, err := PDF(ac3Report())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"8 / 1", "4 / 0", "7 / 6", "4 / 3", "87.46", "38.44", "45.55", "73.34", "91.10", "50.00",
		"matched", "no plan", "unknown", "2026-10-20"} {
		if !pdfHasText(pdf, want) {
			t.Errorf("PDF lacks %q", want)
		}
	}
	for _, absent := range []string{"777.77", "-privatemarker-unmatched-plan", "privatemarker_quality", "PrivateMarker_quality"} {
		if pdfHasText(pdf, absent) {
			t.Errorf("PDF shows %q", absent)
		}
	}
}

func ac3Variants() map[string]Report {
	engine := ac3Report()
	engine.Engine = "privatemarker"
	month := ac3Report()
	month.Month = "privatemarker"
	upper := ac3Report()
	upper.Rows[0].PlanPeriods[1].Quality = "PRIVATEMARKER"
	return map[string]Report{"fixture": ac3Report(), "report engine": engine, "month": month, "upper quality": upper}
}

func TestAC3EvidenceHasNoPrivateData(t *testing.T) {
	for name, r := range ac3Variants() {
		data, err := EvidenceCSV(r)
		if err != nil {
			t.Fatal(err)
		}
		low := strings.ToLower(string(data))
		for _, s := range ac3Secrets {
			if strings.Contains(low, s) {
				t.Errorf("%s: shareable export contains %q", name, s)
			}
		}
	}
}

func ac3CheckBound(t *testing.T, col, v string) {
	t.Helper()
	if v == "" {
		return
	}
	tm, err := time.Parse(time.RFC3339, v)
	lo, hi := ac3T("2026-10-01T00:00:00Z"), ac3T("2026-11-01T00:00:00Z")
	if err != nil || tm.Before(lo) || tm.After(hi) || v != tm.UTC().Format(time.RFC3339Nano) {
		t.Errorf("%s = %q is not a UTC bound inside the month", col, v)
	}
}

// ac3CheckCell classifies every column: closed enum, month bound or rounded number. A new free-text column fails.
func ac3CheckCell(t *testing.T, col, v string) {
	t.Helper()
	switch {
	case ac3Closed[col] != nil:
		if !ac3Closed[col][v] {
			t.Errorf("%s = %q is outside its closed set", col, v)
		}
	case strings.HasPrefix(col, "effective_"):
		ac3CheckBound(t, col, v)
	default:
		if v != "" && !ac3Decimal.MatchString(v) {
			t.Errorf("%s = %q is not a count or rounded value", col, v)
		}
	}
}

func TestAC3EvidenceColumnsAreClosed(t *testing.T) {
	ev := ac3Render(t, EvidenceCSV, ac3Report())
	if strings.Join(ev.header, ",") != strings.Join(evidenceHeader, ",") {
		t.Fatalf("header %v", ev.header)
	}
	for i := range ev.rows {
		for j, col := range ev.header {
			ac3CheckCell(t, col, ev.rows[i][j])
		}
	}
}

func TestAC3MonthAndBoundaries(t *testing.T) {
	cases := []struct {
		name            string
		edit            func(*Report)
		month, from, to string
	}{
		{"invalid month", func(r *Report) { r.Month = "2026-13" }, "", "", ""},
		{"short month", func(r *Report) { r.Month = "2026-1" }, "", "", ""},
		{"text month", func(r *Report) { r.Month = "privatemarker" }, "", "", ""},
		{"window from month", func(r *Report) { r.From, r.To = time.Time{}, time.Time{} }, "2026-10", "2026-10-20T00:00:00Z", "2026-11-01T00:00:00Z"},
		{"partial month", func(r *Report) { r.To = ac3T("2026-10-25T00:00:00Z") }, "2026-10", "2026-10-20T00:00:00Z", "2026-10-25T00:00:00Z"},
		{"window wider than month", func(r *Report) { r.From, r.To = ac3T("2026-09-01T00:00:00Z"), ac3T("2026-12-31T00:00:00Z") }, "2026-10", "2026-10-20T00:00:00Z", "2026-11-01T00:00:00Z"},
		{"period after window", func(r *Report) { r.To = ac3T("2026-10-10T00:00:00Z") }, "2026-10", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := ac3Report()
			c.edit(&r)
			ac3Render(t, EvidenceCSV, r).expect(t, 2, map[string]string{"month": c.month, "effective_from_utc": c.from, "effective_to_utc": c.to})
		})
	}
}

// TestAC3FractionalBoundsKeepPrecision feeds microsecond times, as clock_timestamp stores them, through both CSV
// exports and checks that the JSON report carries the same instants.
func TestAC3FractionalBoundsKeepPrecision(t *testing.T) {
	const cut, first = "2026-10-20T00:00:00.123456Z", "2026-10-03T04:05:06.654321Z"
	r := ac3Report()
	r.Rows[0].PlanPeriods[0].EffectiveTo = ac3TP(cut)
	r.Rows[0].PlanPeriods[0].FirstSample = ac3T(first)
	r.Rows[0].PlanPeriods[1].EffectiveFrom = ac3TP(cut)
	ev := ac3Render(t, EvidenceCSV, r)
	ac3CheckAll(t, ev)
	ev.expect(t, 1, map[string]string{"effective_to_utc": cut})
	ev.expect(t, 2, map[string]string{"effective_from_utc": cut})
	own := ac3Render(t, PlanPeriodsCSV, r)
	own.expect(t, 1, map[string]string{"effective_to_utc": cut, "first_sample_utc": first})
	own.expect(t, 2, map[string]string{"effective_from_utc": cut})
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{ev.cell(t, 1, "effective_to_utc"), ev.cell(t, 2, "effective_from_utc"), own.cell(t, 1, "first_sample_utc")} {
		if !bytes.Contains(raw, []byte(strconv.Quote(v))) {
			t.Errorf("JSON report lacks CSV time %q", v)
		}
	}
}

func TestAC3EngineQualityCoverageCodes(t *testing.T) {
	cases := []struct {
		name string
		edit func(*Report)
		row  int
		want map[string]string
	}{
		{"empty report engine is primary", func(r *Report) { r.Engine = "" }, 0, map[string]string{"engine": "primary"}},
		{"engine case is not folded", func(r *Report) { r.Engine = "PRIMARY" }, 0, map[string]string{"engine": "unknown"}},
		{"empty period engine inherits", func(r *Report) { r.Rows[0].PlanPeriods[1].Engine = "" }, 2, map[string]string{"engine": "primary"}},
		{"empty quality is unknown", func(r *Report) { r.Rows[0].PlanPeriods[1].Quality = "" }, 2,
			map[string]string{"quality": "unknown", "plan_down_mbps": "", "plan_down_percent": "", "plan_up_percent": ""}},
		{"full coverage", func(r *Report) {
			r.Rows[0].UnmatchedTests = 0
			r.Rows[0].PlanPeriods = r.Rows[0].PlanPeriods[:1]
		}, 0, map[string]string{"plan_coverage": "complete"}},
		{"no coverage", func(r *Report) {
			r.Rows[0].PlanPeriods[0].Quality = "privatemarker"
			r.Rows[0].UnmatchedTests = r.Rows[0].Tests
		}, 0, map[string]string{"plan_coverage": "none"}},
		{"no samples", func(r *Report) {
			r.Rows[0].Tests, r.Rows[0].Failures, r.Rows[0].UnmatchedTests = 0, 0, 0
			r.Rows[0].PlanPeriods = nil
		}, 0, map[string]string{"plan_coverage": "no_samples"}},
		{"lower-case privatemarker quality is unknown", func(r *Report) { r.Rows[0].PlanPeriods[0].Quality = "privatemarker" }, 1,
			map[string]string{"quality": "unknown", "plan_down_mbps": "", "plan_down_percent": "", "plan_up_percent": ""}},
		{"lower-case privatemarker report engine is unknown", func(r *Report) { r.Engine = "privatemarker" }, 0, map[string]string{"engine": "unknown"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := ac3Report()
			c.edit(&r)
			ac3Render(t, EvidenceCSV, r).expect(t, c.row, c.want)
		})
	}
}

func ac3CheckAll(t *testing.T, ev ac3Table) {
	t.Helper()
	for i := range ev.rows {
		for j, col := range ev.header {
			ac3CheckCell(t, col, ev.rows[i][j])
		}
	}
}

var ac3NoPlanValues = map[string]string{"plan_down_mbps": "", "plan_up_mbps": "", "plan_down_percent": "", "plan_up_percent": ""}

func TestAC3ValidCodesSurvive(t *testing.T) {
	for _, engine := range []string{"primary", "ookla", "librespeed"} {
		r := ac3Report()
		r.Engine = engine
		r.Rows[0].PlanPeriods[0].Engine = engine
		r.Rows[0].PlanPeriods[1].Engine = ""
		ev := ac3Render(t, EvidenceCSV, r)
		ac3CheckAll(t, ev)
		for i := range ev.rows {
			ev.expect(t, i, map[string]string{"engine": engine})
		}
	}
	for _, q := range []string{QualityMatched, QualityNoPlan, QualityISPMismatch, QualityUnknownHistory, QualityUnknownISP} {
		r := ac3Report()
		r.Rows[0].PlanPeriods[1].Quality = q
		ev := ac3Render(t, EvidenceCSV, r)
		ac3CheckAll(t, ev)
		ev.expect(t, 0, map[string]string{"quality": ""})
		ev.expect(t, 2, map[string]string{"quality": q})
		if q != QualityMatched {
			ev.expect(t, 2, ac3NoPlanValues)
			ev.expect(t, 2, map[string]string{"explanation": unmatchedPlanNote})
		}
	}
}

func TestAC3CoverageCodesSurvive(t *testing.T) {
	cases := []struct {
		tests, unmatched int
		want             string
	}{{12, 0, "complete"}, {12, 4, "partial"}, {12, 12, "none"}, {0, 0, "no_samples"}}
	for _, c := range cases {
		r := ac3Report()
		r.Rows[0].Tests, r.Rows[0].UnmatchedTests = c.tests, c.unmatched
		r.Rows[0].PlanCoverage = "PrivateMarker"
		ev := ac3Render(t, EvidenceCSV, r)
		ac3CheckAll(t, ev)
		ev.expect(t, 0, map[string]string{"plan_coverage": c.want})
	}
}

// TestAC3PrivateMarkerCodesRejected feeds marker and near-miss text into every categorical source. Only closed
// codes may come out, and an unknown quality never carries a plan value or plan percentage.
func TestAC3PrivateMarkerCodesRejected(t *testing.T) {
	for _, v := range []string{"privatemarker", "PrivateMarker", "PRIVATEMARKER", "Primary", "OOKLA", " librespeed", "matched ", "Unknown_ISP"} {
		r := ac3Report()
		r.Engine = v
		r.Rows[0].PlanCoverage = v
		for i := range r.Rows[0].PlanPeriods {
			r.Rows[0].PlanPeriods[i].Engine = v
			r.Rows[0].PlanPeriods[i].Quality = v
		}
		ev := ac3Render(t, EvidenceCSV, r)
		if len(ev.rows) != 3 {
			t.Fatalf("%q: records %d, want 3", v, len(ev.rows))
		}
		ac3CheckAll(t, ev)
		ev.expect(t, 0, map[string]string{"engine": "unknown", "quality": "", "plan_coverage": "partial"})
		for i := 1; i < len(ev.rows); i++ {
			ev.expect(t, i, map[string]string{"engine": "unknown", "quality": "unknown", "explanation": unmatchedPlanNote})
			ev.expect(t, i, ac3NoPlanValues)
		}
		data, err := EvidenceCSV(r)
		if err != nil {
			t.Fatal(err)
		}
		low := strings.ToLower(string(data))
		for _, s := range []string{"privatemarker", "777.77", " librespeed"} {
			if strings.Contains(low, s) {
				t.Errorf("%q: shareable export contains %q", v, s)
			}
		}
	}
}
