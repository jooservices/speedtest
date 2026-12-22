package report

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Export scopes. A group record carries the ISP and node totals of one Row. A period record is one PlanPeriod of
// that Row. A consumer that adds up counts must filter by scope, so that no test is counted twice.
const (
	ExportScopeGroup  = "group"
	ExportScopePeriod = "period"

	// exportTimezone is the zone of every time an export renders.
	exportTimezone = "UTC"
)

// unmatchedPlanNote is fixed text, so it is safe in the redacted export.
const unmatchedPlanNote = "No verified plan matched this period, so no plan value or plan percentage is given. Attach a plan in plan configuration. Expected values are node targets, not plan values. / Không có gói cước đã xác minh khớp với giai đoạn này nên không có giá trị hay tỷ lệ theo gói. Hãy gắn gói cước trong phần cấu hình gói. Giá trị kỳ vọng là mục tiêu của nút, không phải giá trị của gói cước."

// evidenceHeader is the allowlist of the redacted, shareable export. Every value is a month, a fixed code, an
// ordinal, a count, a measured speed, a percentage, a flag or an effective bound clamped to the month.
// It holds no names, IDs, IPs, locations, tokens, labels, raw user strings or individual sample times.
var evidenceHeader = []string{"month", "timezone", "scope", "group", "period", "quality", "engine", "effective_from_utc", "effective_to_utc",
	"tests", "failures", "unmatched_plan_tests", "plan_coverage", "down_samples", "up_samples", "distinct_servers",
	"avg_down_mbps", "p95_down_mbps", "avg_up_mbps", "p95_up_mbps",
	"plan_down_mbps", "plan_up_mbps", "plan_down_percent", "plan_up_percent",
	"expected_down_mbps", "expected_up_mbps", "expected_down_plan_default", "expected_up_plan_default",
	"expected_down_percent", "expected_up_percent", "explanation"}

// periodsOwnerHeader extends evidenceHeader with the owner-only columns of the full periods export.
var periodsOwnerHeader = []string{"isp", "asn", "node", "plan", "first_sample_utc", "last_sample_utc", "assignment_version", "plan_version"}

// Closed vocabularies of the categorical export columns. Nothing outside them is ever rendered, whatever the store holds.
const (
	exportQualityUnknown   = "unknown"
	exportEnginePrimary    = "primary"
	exportEngineOokla      = "ookla"
	exportEngineLibrespeed = "librespeed"
	exportEngineUnknown    = "unknown"
)

// exportEngines is the closed engine allowlist. Add a code only when the store accepts it as an engine filter.
var exportEngines = map[string]bool{exportEnginePrimary: true, exportEngineOokla: true, exportEngineLibrespeed: true}

// exportQualities is the closed quality allowlist: exactly the canonical report quality codes.
var exportQualities = map[string]bool{QualityMatched: true, QualityNoPlan: true, QualityISPMismatch: true,
	QualityUnknownHistory: true, QualityUnknownISP: true}

// exportRecord is the single typed projection behind the periods CSV, the evidence CSV and the PDF period table.
type exportRecord struct {
	scope                        string
	group, period                int
	quality, engine, coverage    string
	from, to                     time.Time
	tieFrom, tieTo               bool
	tests, failures              int
	unmatched                    *int
	downSamples, upSamples       *int
	servers                      *int
	avgDown, p95Down             *float64
	avgUp, p95Up                 *float64
	planDown, planUp             *float64
	planDownPct, planUpPct       *float64
	expDown, expUp               *float64
	expDownPct, expUpPct         *float64
	expDownDefault, expUpDefault *bool

	// Owner-only fields. safeCells never reads them.
	isp, node, plan                string
	asn                            int64
	firstSample, lastSample        time.Time
	assignmentVersion, planVersion *int64
}

// exportRecords lists, per Row, one group record followed by its period records, in report order.
func exportRecords(r Report) []exportRecord {
	out := []exportRecord{}
	for i, row := range r.Rows {
		out = append(out, groupExportRecord(r, i+1, row))
		for j, p := range row.PlanPeriods {
			out = append(out, periodExportRecord(r, i+1, j+1, row, p))
		}
	}
	return out
}

// groupExportRecord never carries plan or expected values, so a row-level legacy target is not shown as a plan.
func groupExportRecord(r Report, group int, row Row) exportRecord {
	from, to := exportClamp(r, nil, nil)
	unmatched := row.UnmatchedTests
	return exportRecord{scope: ExportScopeGroup, group: group, engine: exportEngine(r), coverage: exportCoverage(row), from: from, to: to,
		tests: row.Tests, failures: row.Failures, unmatched: &unmatched,
		avgDown: row.AvgDown, p95Down: row.P95Down, avgUp: row.AvgUp, p95Up: row.P95Up,
		isp: row.ISP, asn: row.ASN, node: row.Node}
}

// periodExportRecord copies plan values only from a matched period. An unmatched period keeps its separately
// labelled expected targets and never gains a plan, a plan speed or a plan percentage.
func periodExportRecord(r Report, group, period int, row Row, p PlanPeriod) exportRecord {
	from, to := exportClamp(r, p.EffectiveFrom, p.EffectiveTo)
	// A side left null by a same-instant ISP switch stays unset: clamping it would widen it to the whole month.
	// The PDF marks it unknown rather than open. Ordinary null bounds still clamp to the month.
	if p.tieFrom {
		from = time.Time{}
	}
	if p.tieTo {
		to = time.Time{}
	}
	down, up, servers := p.DownSamples, p.UpSamples, p.Servers
	e := exportRecord{scope: ExportScopePeriod, group: group, period: period, quality: exportQuality(p.Quality), engine: exportPeriodEngine(r, p),
		from: from, to: to, tieFrom: p.tieFrom, tieTo: p.tieTo, tests: p.Tests, failures: p.Failures, downSamples: &down, upSamples: &up, servers: &servers,
		avgDown: p.AvgDown, p95Down: p.P95Down, avgUp: p.AvgUp, p95Up: p.P95Up,
		expDown: p.ExpectedDown, expUp: p.ExpectedUp, expDownPct: p.ExpectedDownPct, expUpPct: p.ExpectedUpPct,
		expDownDefault: p.ExpectedDownFromPlan, expUpDefault: p.ExpectedUpFromPlan,
		isp: row.ISP, asn: row.ASN, node: row.Node, firstSample: p.FirstSample, lastSample: p.LastSample,
		assignmentVersion: p.AssignmentVersion, planVersion: p.PlanVersion}
	if e.matched() {
		e.plan, e.planDown, e.planUp, e.planDownPct, e.planUpPct = planName(p.Plan), p.PlanDown, p.PlanUp, p.PlanDownPct, p.PlanUpPct
	}
	return e
}

func (e exportRecord) matched() bool {
	return e.scope == ExportScopePeriod && e.quality == QualityMatched
}

func (e exportRecord) explanation() string {
	if e.scope == ExportScopePeriod && !e.matched() {
		return unmatchedPlanNote
	}
	return ""
}

// exportWindow is the report window cut to its calendar month in UTC. ok is false for an invalid month or an
// empty window, so no bound is ever rendered outside the month.
func exportWindow(r Report) (start, end time.Time, ok bool) {
	m, err := time.Parse("2006-01", r.Month)
	if err != nil || m.Format("2006-01") != r.Month {
		return time.Time{}, time.Time{}, false
	}
	start, end = exportLater(m.UTC(), r.From), exportEarlier(m.UTC().AddDate(0, 1, 0), r.To)
	return start, end, start.Before(end)
}

// exportClamp bounds an effective range to the month window, so an open or earlier bound never leaves the month.
// A range outside the window, or any range of an invalid month, renders no bounds at all.
func exportClamp(r Report, from, to *time.Time) (time.Time, time.Time) {
	start, end, ok := exportWindow(r)
	if !ok {
		return time.Time{}, time.Time{}
	}
	if from != nil {
		start = exportLater(start, *from)
	}
	if to != nil {
		end = exportEarlier(end, *to)
	}
	if end.Before(start) {
		return time.Time{}, time.Time{}
	}
	return start, end
}

// exportLater returns b when it is set and after a.
func exportLater(a, b time.Time) time.Time {
	if !b.IsZero() && b.After(a) {
		return b.UTC()
	}
	return a
}

// exportEarlier returns b when it is set and before a.
func exportEarlier(a, b time.Time) time.Time {
	if !b.IsZero() && b.Before(a) {
		return b.UTC()
	}
	return a
}

// safeCells renders only allowlisted values, in evidenceHeader order.
func (e exportRecord) safeCells(r Report) []string {
	return []string{exportMonth(r), exportTimezone, e.scope, strconv.Itoa(e.group), exportOrdinal(e.period),
		e.quality, e.engine, exportUTC(e.from), exportUTC(e.to),
		strconv.Itoa(e.tests), strconv.Itoa(e.failures), exportInt(e.unmatched), e.coverage,
		exportInt(e.downSamples), exportInt(e.upSamples), exportInt(e.servers),
		num(e.avgDown), num(e.p95Down), num(e.avgUp), num(e.p95Up),
		num(e.planDown), num(e.planUp), num(e.planDownPct), num(e.planUpPct),
		num(e.expDown), num(e.expUp), exportBool(e.expDownDefault), exportBool(e.expUpDefault),
		num(e.expDownPct), num(e.expUpPct), e.explanation()}
}

// ownerCells appends the identifying owner-only columns, each guarded against spreadsheet formulas.
func (e exportRecord) ownerCells(r Report) []string {
	return append(e.safeCells(r), safeCell(e.isp), strconv.FormatInt(e.asn, 10), safeCell(e.node), safeCell(e.plan),
		exportUTC(e.firstSample), exportUTC(e.lastSample), exportInt64(e.assignmentVersion), exportInt64(e.planVersion))
}

// EvidenceCSV renders the redacted export that is safe to share outside. It is produced only on explicit request.
func EvidenceCSV(r Report) ([]byte, error) {
	recs := exportRecords(r)
	rows := make([][]string, 0, len(recs))
	for _, e := range recs {
		rows = append(rows, e.safeCells(r))
	}
	return writeExportCSV(evidenceHeader, rows)
}

// PlanPeriodsCSV renders the owner's full plan period export: the evidence columns plus identifying columns.
func PlanPeriodsCSV(r Report) ([]byte, error) {
	recs := exportRecords(r)
	rows := make([][]string, 0, len(recs))
	for _, e := range recs {
		rows = append(rows, e.ownerCells(r))
	}
	header := make([]string, 0, len(evidenceHeader)+len(periodsOwnerHeader))
	header = append(header, evidenceHeader...)
	header = append(header, periodsOwnerHeader...)
	return writeExportCSV(header, rows)
}

func writeExportCSV(header []string, rows [][]string) ([]byte, error) {
	var buf bytes.Buffer
	if err := csv.NewWriter(&buf).WriteAll(append([][]string{header}, rows...)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func matchedPlanTests(row Row) int {
	n := 0
	for _, p := range row.PlanPeriods {
		if p.Quality == QualityMatched {
			n += p.Tests
		}
	}
	return n
}

// exportEngine is the report engine as a closed code. An empty engine is the primary engine.
func exportEngine(r Report) string {
	if r.Engine == "" {
		return exportEnginePrimary
	}
	return exportEngineCode(r.Engine)
}

func exportPeriodEngine(r Report, p PlanPeriod) string {
	if p.Engine == "" {
		return exportEngine(r)
	}
	return exportEngineCode(p.Engine)
}

// exportEngineCode passes only an exact allowlisted engine. Any other text, in any case, becomes unknown.
func exportEngineCode(s string) string {
	if exportEngines[s] {
		return s
	}
	return exportEngineUnknown
}

// exportQuality passes only an exact canonical quality code. Any other text, in any case, becomes unknown.
func exportQuality(q string) string {
	if exportQualities[q] {
		return q
	}
	return exportQualityUnknown
}

// exportCoverage derives the canonical report.go coverage code (complete, partial, none, no_samples) from the
// counts, never from the stored coverage text.
func exportCoverage(row Row) string {
	return coverage(row.Tests, row.UnmatchedTests)
}

// exportMonth renders the month only when it is a real calendar month with a non-empty window.
func exportMonth(r Report) string {
	if _, _, ok := exportWindow(r); ok {
		return r.Month
	}
	return ""
}

// exportUTC keeps sub-second precision. Stored bounds come from clock_timestamp and carry microseconds, so
// truncating to seconds would make adjacent period bounds collide or drift from the JSON report.
func exportUTC(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func exportInt(v *int) string {
	if v == nil {
		return ""
	}
	return strconv.Itoa(*v)
}

func exportInt64(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}

func exportBool(v *bool) string {
	if v == nil {
		return ""
	}
	return strconv.FormatBool(*v)
}

func exportOrdinal(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// pdfValues renders one period for the owner PDF in pdfPeriodTable column order.
func (e exportRecord) pdfValues() []string {
	return []string{e.isp + " / " + e.node, pdfRange(e), pdfQuality(e), e.engine,
		fmt.Sprintf("%d / %d", e.tests, e.failures), pdfCount(e.downSamples) + " / " + pdfCount(e.upSamples), pdfCount(e.servers),
		pdfPair(e.avgDown, e.avgUp), pdfPair(e.p95Down, e.p95Up), pdfPlan(e), pdfPair(e.planDownPct, e.planUpPct),
		pdfExpected(e), pdfPair(e.expDownPct, e.expUpPct)}
}

func pdfQuality(e exportRecord) string {
	if e.matched() {
		return "matched / khớp"
	}
	q := e.quality
	if q == "" {
		q = "unknown"
	}
	return q + " - no plan / không có gói"
}

func pdfPlan(e exportRecord) string {
	if !e.matched() {
		return "No matched plan; configure the plan / Chưa có gói khớp; hãy cấu hình gói"
	}
	return strings.TrimSpace(e.plan + " " + pdfPair(e.planDown, e.planUp) + " Mbps")
}

func pdfExpected(e exportRecord) string {
	return "Target, not plan / Mục tiêu, không phải gói: " + pdfPair(e.expDown, e.expUp) + " Mbps (" +
		pdfSource(e.expDownDefault) + " / " + pdfSource(e.expUpDefault) + ")"
}

func pdfSource(v *bool) string {
	if v == nil {
		return "n/a"
	}
	if *v {
		return "plan default / mặc định gói"
	}
	return "node target / mục tiêu nút"
}

// pdfRange renders a period range. A side left null by a same-instant ISP switch is unknown, never open.
func pdfRange(e exportRecord) string {
	return pdfBound(e.from, e.tieFrom) + " - " + pdfBound(e.to, e.tieTo)
}

func pdfBound(t time.Time, tie bool) string {
	if tie {
		return "unknown / không rõ"
	}
	return pdfTime(t)
}

func pdfTime(t time.Time) string {
	if t.IsZero() {
		return "open / mở"
	}
	return t.UTC().Format("2006-01-02 15:04")
}

func pdfNum(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return num(v)
}

func pdfPair(a, b *float64) string { return pdfNum(a) + " / " + pdfNum(b) }

func pdfCount(v *int) string {
	if v == nil {
		return "n/a"
	}
	return strconv.Itoa(*v)
}
