package report

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type fakePool struct {
	txOptions                  []pgx.TxOptions
	beginErr, commitErr        error
	commits, rollbacks, direct int

	main, worst, changes, periods [][]any
	err                           error
	failOn, failQuery             string
	args, periodArgs              [][]any
}

// Query counts reads outside a transaction, which Build must never make.
func (f *fakePool) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.direct++
	return f.query(sql, args)
}

// BeginTx opens a fake snapshot whose reads come from the same fixtures.
func (f *fakePool) BeginTx(_ context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	f.txOptions = append(f.txOptions, options)
	return &fakeTx{pool: f}, nil
}

// fakeTx embeds pgx.Tx for the methods the report never calls; calling one would panic.
type fakeTx struct {
	pgx.Tx
	pool   *fakePool
	closed bool
}

func (t *fakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.closed {
		return nil, pgx.ErrTxClosed
	}
	return t.pool.query(sql, args)
}

func (t *fakeTx) Commit(context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	t.pool.commits++
	return t.pool.commitErr
}

func (t *fakeTx) Rollback(context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	t.pool.rollbacks++
	return nil
}

// query routes each report query to its fixture rows. Plan period arguments are kept apart from args,
// so assertions on the last metric query keep pointing at the changes query.
func (f *fakePool) query(sql string, args []any) (pgx.Rows, error) {
	kind := fakeQueryKind(sql)
	if kind == "periods" {
		f.periodArgs = append(f.periodArgs, args)
	} else {
		f.args = append(f.args, args)
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.failQuery == kind {
		return nil, errors.New("query failed")
	}
	return &rows{data: f.data(kind), err: f.rowErr(kind)}, nil
}

func fakeQueryKind(sql string) string {
	switch {
	case strings.Contains(sql, "FROM classified"):
		return "periods"
	case strings.Contains(sql, "row_number()"):
		return "worst"
	case strings.Contains(sql, "FROM node_ip_history\nWHERE"):
		return "changes"
	}
	return "main"
}

// data returns the fixture rows for kind. Without explicit periods, mainRow plan columns supply them.
func (f *fakePool) data(kind string) [][]any {
	switch kind {
	case "worst":
		return f.worst
	case "changes":
		return f.changes
	case "periods":
		if f.periods == nil {
			return fakeLegacyPeriods(f.main)
		}
		return f.periods
	}
	return f.main
}

func (f *fakePool) rowErr(name string) error {
	if f.failOn == name {
		return errors.New("rows failed")
	}
	return nil
}

type rows struct {
	data [][]any
	i    int
	err  error
}

func (r *rows) Close()                                       {}
func (r *rows) Err() error                                   { return r.err }
func (r *rows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *rows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *rows) RawValues() [][]byte                          { return nil }
func (r *rows) Values() ([]any, error)                       { return nil, nil }
func (r *rows) Conn() *pgx.Conn                              { return nil }
func (r *rows) TypeMap() *pgtype.Map                         { return nil }
func (r *rows) Next() bool                                   { r.i++; return r.i <= len(r.data) }
func (r *rows) Scan(dest ...any) error {
	row := r.data[r.i-1]
	if len(row) == 1 {
		return errors.New("scan failed")
	}
	for i, d := range dest {
		if err := fakeAssign(d, row[i]); err != nil {
			return err
		}
	}
	return nil
}

// fakeAssign copies one fixture value the way pgx would. A nil value leaves pointer targets nil.
func fakeAssign(dest, value any) error {
	switch p := dest.(type) {
	case *string:
		*p = value.(string)
	case *int:
		*p = value.(int)
	case *int64:
		*p = value.(int64)
	case *bool:
		*p = value.(bool)
	case *time.Time:
		*p = value.(time.Time)
	case **string:
		fakeSetString(p, value)
	default:
		return fakeAssignPointer(dest, value)
	}
	return nil
}

func fakeAssignPointer(dest, value any) error {
	switch p := dest.(type) {
	case **int:
		fakeSetPtr(p, value)
	case **int64:
		fakeSetPtr(p, value)
	case **float64:
		fakeSetPtr(p, value)
	case **bool:
		fakeSetPtr(p, value)
	case **time.Time:
		fakeSetPtr(p, value)
	default:
		return fmt.Errorf("unsupported %T", dest)
	}
	return nil
}

func fakeSetPtr[T any](p **T, value any) {
	if value != nil {
		v := value.(T)
		*p = &v
	}
}

// fakeSetString accepts a string or a *string fixture, since mainRow passes plans by pointer.
func fakeSetString(p **string, value any) {
	switch v := value.(type) {
	case nil:
	case *string:
		*p = v
	default:
		s := v.(string)
		*p = &s
	}
}

var now = time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC)

// mainRow is one scanned report row. The plan and advertised speed after the scanned columns feed
// fakeLegacyPeriods, so these fixtures still describe one plan interval per row.
func mainRow(isp, node string, plan *string, adv, avg any) []any {
	return []any{"i-1", isp, int64(7552), node, node + "-name", 100, 5, avg, avg, avg, avg, 25, nil, nil, plan, adv}
}

// fakePeriod is one plan period row in the column order of periodSQL.
type fakePeriod struct {
	isp, node, quality         string
	version, from, to          any
	plan, planDown, planUp     any
	expDown, expUp, expDefault any
	tests, failures            int
	avgDown, avgUp             any
	tieFrom, tieTo             bool
}

func (p fakePeriod) row() []any {
	first := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
	ok := p.tests - p.failures
	return []any{p.isp, p.node, p.quality, "ookla", p.version, p.version, p.from, p.to, first, first.Add(time.Hour),
		p.plan, p.planDown, p.planUp, p.expDown, p.expUp, p.expDefault, p.expDefault,
		p.tests, p.failures, ok, ok, 1, p.avgDown, p.avgDown, p.avgUp, p.avgUp, p.tieFrom, p.tieTo}
}

// fakeLegacyPeriods derives one matched period per mainRow with a plan, and a no_plan period otherwise.
func fakeLegacyPeriods(main [][]any) [][]any {
	var out [][]any
	for _, m := range main {
		if len(m) < 16 {
			continue
		}
		quality := QualityMatched
		if plan, _ := m[14].(*string); plan == nil {
			quality = QualityNoPlan
		}
		p := fakePeriod{isp: m[0].(string), node: m[3].(string), quality: quality, plan: m[14], planDown: m[15], planUp: m[15],
			tests: m[5].(int), failures: m[6].(int), avgDown: m[7], avgUp: m[9]}
		out = append(out, p.row())
	}
	return out
}

func fakePctIs(got *float64, want float64) bool {
	return got != nil && *got == want
}

func TestWindowAndPreviousMonth(t *testing.T) {
	from, to, err := Window("2026-10", now)
	if err != nil || !from.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) || !to.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%v %v %v", from, to, err)
	}
	for _, bad := range []string{"", "2026-13", "2026-1", "26-10", "2026-10-01", "1999-01", "2027-01"} {
		if _, _, err := Window(bad, now); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
	if PreviousMonth(now) != "2026-10" || PreviousMonth(time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)) != "2025-12" {
		t.Fatal("previous month")
	}
}

func TestBuildMergesSections(t *testing.T) {
	plan := "Fast 300"
	f := &fakePool{
		main:    [][]any{mainRow("Viettel", "n1", &plan, 300.0, 270.0), mainRow("Viettel", "n2", nil, nil, nil)},
		worst:   [][]any{{"i-1", "n1", 3}, {"i-1", "n1", 4}},
		changes: [][]any{{"i-1", "n2", 2}},
	}
	s := &Store{DB: f, Now: func() time.Time { return now }}
	r, err := s.Build(context.Background(), "2026-10", "", "")
	if err != nil || len(r.Rows) != 2 || r.Partial {
		t.Fatalf("%v %#v", err, r)
	}
	a, b := r.Rows[0], r.Rows[1]
	if *a.DeliveredPct != 90 || a.DowntimeMin != 25 || len(a.WorstHours) != 2 || b.IPChanges != 2 || b.DeliveredPct != nil || b.WorstHours == nil {
		t.Fatalf("%#v %#v", a, b)
	}
	// An explicit engine and ISP add their arguments; the current month is partial.
	if _, err = s.Build(context.Background(), "2026-11", "librespeed", "00000000-0000-4000-8000-000000000001"); err != nil {
		t.Fatal(err)
	}
	last := f.args[len(f.args)-1]
	if len(last) != 3 || last[2] != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("changes args %v", last)
	}
}

func TestBuildPartialEmptyAndErrors(t *testing.T) {
	s := &Store{DB: &fakePool{}, Now: func() time.Time { return now }}
	r, err := s.Build(context.Background(), "2026-11", "", "")
	if err != nil || !r.Partial || len(r.Rows) != 0 || r.Rows == nil {
		t.Fatalf("%v %#v", err, r)
	}
	if _, err = s.Build(context.Background(), "nope", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	plan := "p"
	good := [][]any{mainRow("A", "n1", &plan, 100.0, 90.0)}
	for _, name := range []string{"main", "worst", "changes"} {
		bad := &Store{DB: &fakePool{main: good, worst: [][]any{{"i-1", "n1", 1}}, changes: [][]any{{"i-1", "n1", 1}}, failOn: name}, Now: s.Now}
		if _, err = bad.Build(context.Background(), "2026-10", "", ""); err == nil {
			t.Fatalf("%s: error swallowed", name)
		}
	}
	for _, name := range []string{"main", "worst", "changes"} {
		f := &fakePool{main: [][]any{{"short"}}, worst: [][]any{{"short"}}, changes: [][]any{{"short"}}}
		if name != "main" {
			f.main = good
		}
		if _, err = (&Store{DB: f, Now: s.Now}).Build(context.Background(), "2026-10", "", ""); err == nil {
			t.Fatalf("%s: scan error swallowed", name)
		}
	}
	if _, err = (&Store{DB: &fakePool{err: errors.New("down")}, Now: s.Now}).Build(context.Background(), "2026-10", "", ""); err == nil {
		t.Fatal("query error swallowed")
	}
	if (&Store{DB: &fakePool{}}).now().IsZero() {
		t.Fatal("default clock")
	}
}

func TestBuildReadsOneReadOnlySnapshot(t *testing.T) {
	plan := "p"
	full := [][]any{mainRow("A", "n1", &plan, 100.0, 90.0)}
	t.Run("empty", func(t *testing.T) { checkCommittedSnapshot(t, &fakePool{}, 1) })
	t.Run("full", func(t *testing.T) { checkCommittedSnapshot(t, &fakePool{main: full}, 4) })
	t.Run("errors", func(t *testing.T) { checkSnapshotErrors(t, full) })
}

// buildSnapshot runs Build for October against f with the fixed test clock.
func buildSnapshot(t *testing.T, f *fakePool) error {
	t.Helper()
	_, err := (&Store{DB: f, Now: func() time.Time { return now }}).Build(t.Context(), "2026-10", "", "")
	return err
}

// checkCommittedSnapshot asserts one committed read-only snapshot that serves all reads.
func checkCommittedSnapshot(t *testing.T, f *fakePool, reads int) {
	t.Helper()
	if err := buildSnapshot(t, f); err != nil {
		t.Fatal(err)
	}
	want := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if len(f.txOptions) != 1 || f.txOptions[0] != want || f.commits != 1 || f.rollbacks != 0 || f.direct != 0 {
		t.Fatalf("want one committed snapshot and no direct reads: %+v", f)
	}
	if len(f.args)+len(f.periodArgs) != reads {
		t.Fatal("row totals and enrichment must share the snapshot")
	}
}

// checkSnapshotErrors asserts begin, commit and query errors surface and a failed read rolls back.
func checkSnapshotErrors(t *testing.T, main [][]any) {
	t.Helper()
	failed := &fakePool{main: main, failQuery: "periods"}
	for name, f := range map[string]*fakePool{
		"begin":  {beginErr: errors.New("begin failed")},
		"commit": {commitErr: errors.New("commit failed")},
		"query":  failed,
	} {
		if err := buildSnapshot(t, f); err == nil {
			t.Fatalf("%s: error swallowed", name)
		}
	}
	if failed.rollbacks != 1 || failed.commits != 0 {
		t.Fatalf("failed read must roll back: %+v", failed)
	}
}

func TestBuildKeepsPlanPeriodsSeparate(t *testing.T) {
	plan := "Fast 100"
	from := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	matched := fakePeriod{isp: "i-1", node: "n1", quality: QualityMatched, version: int64(7), from: from, to: from.AddDate(0, 0, 10),
		plan: &plan, planDown: 100.0, planUp: 50.0, expDown: 80.0, expUp: 50.0, expDefault: false, tests: 94, failures: 4, avgDown: 80.0, avgUp: 25.0}
	unknown := fakePeriod{isp: "i-1", node: "n1", quality: QualityUnknownHistory, expDown: 80.0, expUp: 50.0, tests: 6, avgDown: 40.0, avgUp: 25.0}
	f := &fakePool{main: [][]any{mainRow("Viettel", "n1", nil, nil, 70.0)}, periods: [][]any{unknown.row(), matched.row()}}
	r, err := (&Store{DB: f, Now: func() time.Time { return now }}).Build(context.Background(), "2026-10", "", "")
	if err != nil || len(r.Rows) != 1 {
		t.Fatalf("%v %#v", err, r)
	}
	checkBlendedLegacy(t, r.Rows[0])
	checkMatchedPeriod(t, r.Rows[0].PlanPeriods[1], from)
	if p := r.Rows[0].PlanPeriods[0]; p.Plan != nil || p.PlanDownPct != nil || p.PlanUpPct != nil || !fakePctIs(p.ExpectedDownPct, 50) {
		t.Fatalf("unmatched period must not use the expected target as a plan: %#v", p)
	}
}

// checkBlendedLegacy asserts that several periods leave the single-plan legacy fields empty.
func checkBlendedLegacy(t *testing.T, row Row) {
	t.Helper()
	if row.Plan != nil || row.AdvertisedDown != nil || row.AdvertisedUp != nil || row.DeliveredPct != nil {
		t.Fatalf("legacy plan fields blended across periods: %#v", row)
	}
	if row.PlanCoverage != "partial" || row.UnmatchedTests != 6 || len(row.PlanPeriods) != 2 {
		t.Fatalf("coverage: %#v", row)
	}
}

func checkPeriodIdentity(t *testing.T, p PlanPeriod, from time.Time) {
	t.Helper()
	if p.Quality != QualityMatched || p.AssignmentVersion == nil || *p.AssignmentVersion != 7 || p.EffectiveFrom == nil || !p.EffectiveFrom.Equal(from) {
		t.Fatalf("matched period identity: %#v", p)
	}
	if p.ExpectedDownFromPlan == nil || *p.ExpectedDownFromPlan || p.DownSamples != 90 {
		t.Fatalf("matched period counts: %#v", p)
	}
}

func checkMatchedPeriod(t *testing.T, p PlanPeriod, from time.Time) {
	t.Helper()
	checkPeriodIdentity(t, p, from)
	if !fakePctIs(p.PlanDownPct, 80) || !fakePctIs(p.PlanUpPct, 50) || !fakePctIs(p.ExpectedDownPct, 100) || !fakePctIs(p.ExpectedUpPct, 50) {
		t.Fatalf("matched period percentages: %#v", p)
	}
}

func TestApplyPeriodsSingleMatchedFillsLegacyFields(t *testing.T) {
	plan, down, up, pct := "Fast 100", 100.0, 50.0, 80.0
	row := Row{Tests: 3}
	row.applyPeriods([]PlanPeriod{{Quality: QualityMatched, Tests: 3, Plan: &plan, PlanDown: &down, PlanUp: &up, PlanDownPct: &pct}})
	if row.Plan != &plan || row.AdvertisedDown != &down || row.AdvertisedUp != &up || row.DeliveredPct != &pct {
		t.Fatalf("single matched interval must fill legacy fields: %#v", row)
	}
	if row.PlanCoverage != "complete" || row.UnmatchedTests != 0 || len(row.PlanPeriods) != 1 {
		t.Fatalf("coverage: %#v", row)
	}
}

func TestApplyPeriodsCoverage(t *testing.T) {
	plan := "Fast 100"
	cases := []struct {
		tests, unmatched int
		periods          []PlanPeriod
		want             string
	}{
		{0, 0, nil, "no_samples"},
		{2, 2, []PlanPeriod{{Quality: QualityISPMismatch, Tests: 2}}, "none"},
		{5, 0, []PlanPeriod{{Quality: QualityMatched, Tests: 3, Plan: &plan}, {Quality: QualityMatched, Tests: 2, Plan: &plan}}, "complete"},
		{5, 2, []PlanPeriod{{Quality: QualityMatched, Tests: 3, Plan: &plan}, {Quality: QualityNoPlan, Tests: 2}}, "partial"},
	}
	for _, c := range cases {
		row := Row{Tests: c.tests}
		row.applyPeriods(c.periods)
		if row.PlanCoverage != c.want || row.UnmatchedTests != c.unmatched || row.PlanPeriods == nil || row.Plan != nil {
			t.Fatalf("%s: %#v", c.want, row)
		}
	}
}

func TestBuildReportsPlanPeriodErrors(t *testing.T) {
	plan := "p"
	cases := map[string]func(*fakePool){
		"query": func(f *fakePool) { f.failQuery = "periods" },
		"rows":  func(f *fakePool) { f.failOn = "periods" },
		"scan":  func(f *fakePool) { f.periods = [][]any{{"short"}} },
	}
	for name, mutate := range cases {
		f := &fakePool{main: [][]any{mainRow("A", "n1", &plan, 100.0, 90.0)}, worst: [][]any{{"i-1", "n1", 1}}, changes: [][]any{{"i-1", "n1", 1}}}
		mutate(f)
		if _, err := (&Store{DB: f, Now: func() time.Time { return now }}).Build(context.Background(), "2026-10", "", ""); err == nil {
			t.Fatalf("%s: plan period error swallowed", name)
		}
	}
}

func TestBuildScopesPlanPeriodsToISP(t *testing.T) {
	plan := "p"
	f := &fakePool{main: [][]any{mainRow("A", "n1", &plan, 100.0, 90.0)}}
	if _, err := (&Store{DB: f, Now: func() time.Time { return now }}).Build(context.Background(), "2026-10", "", "isp-9"); err != nil {
		t.Fatal(err)
	}
	if len(f.periodArgs) != 1 || len(f.periodArgs[0]) < 3 || f.periodArgs[0][len(f.periodArgs[0])-1] != "isp-9" {
		t.Fatalf("period args %v", f.periodArgs)
	}
}

func sample() Report {
	plan := "=Fast"
	v := 270.0
	pct := 90.0
	from, to, _ := Window("2026-10", now)
	return Report{Month: "2026-10", From: from, To: to, Generated: now, Evidence: measurementEvidence(now, to), Rows: []Row{
		{ISP: "@Viettel (VN)", ASN: 7552, Node: "n1", Plan: &plan, AvgDown: &v, P95Down: &v, DeliveredPct: &pct, Tests: 10, Failures: 1, WorstHours: []int{3, 14}, DowntimeMin: 30, MeasurementGapMin: new(30), IPChanges: 1},
		{ISP: "FPT, Telecom", ASN: 18403, Node: "n2", Tests: 2, MeasurementGapMin: new(0), WorstHours: []int{}},
	}}
}

func TestCSVGuardsFormulasAndQuotes(t *testing.T) {
	raw, err := CSV(sample())
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil || len(recs) != 3 || len(recs[0]) != len(recs[1]) {
		t.Fatalf("%v %v", err, recs)
	}
	if recs[1][1] != "'@Viettel (VN)" || recs[1][4] != "'=Fast" || recs[1][14] != "03 14" || recs[2][1] != "FPT, Telecom" || recs[2][13] != "" {
		t.Fatalf("%v", recs)
	}
}

func TestPDFIsWellFormedAndPaginates(t *testing.T) {
	r := sample()
	r.Partial, r.Engine = true, "ookla"
	r.Rows[0].ISP = "Nguyễn Viễn Thông (AS 7552)"
	r.Rows[0].Node = strings.Repeat("long-node-name-", 9) + "tail"
	pdf, err := PDF(r)
	if err != nil {
		t.Fatal(err)
	}
	text := string(pdf)
	for _, want := range []string{"%PDF-1.3", "%%EOF", "/ToUnicode", "/FontFile2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if !pdfHasText(pdf, "Nguyễn") || !pdfHasText(pdf, "tail") || !pdfHasText(pdf, "partial month") {
		t.Fatal("long value was clipped")
	}
	big := Report{Month: "2026-10"}
	for i := 0; i < 120; i++ {
		big.Rows = append(big.Rows, Row{ISP: "ISP-with-a-very-long-name-that-wraps", Node: "n", Tests: i})
	}
	pagePDF, err := PDF(big)
	if err != nil {
		t.Fatal(err)
	}
	if pages := strings.Count(string(pagePDF), "/Type /Page\n"); pages < 2 {
		t.Fatalf("pages=%d", pages)
	}
	empty, err := PDF(Report{Month: "2026-10"})
	if err != nil || !pdfHasText(empty, "No tests reported this month") {
		t.Fatal("empty report text")
	}
	if !pdfHasText(empty, "engine: primary") {
		t.Fatal("engine name")
	}
}

func pdfHasText(pdf []byte, value string) bool {
	encoded := make([]byte, 0, len(value)*2)
	for _, unit := range utf16.Encode([]rune(value)) {
		var pair [2]byte
		binary.BigEndian.PutUint16(pair[:], unit)
		encoded = append(encoded, pair[:]...)
	}
	marker, endMarker := []byte("stream\n"), []byte("endstream")
	for offset := 0; offset < len(pdf); {
		start := bytes.Index(pdf[offset:], marker)
		if start < 0 {
			return false
		}
		start += offset + len(marker)
		end := bytes.Index(pdf[start:], endMarker)
		if end < 0 {
			return false
		}
		if bytes.Contains(pdf[start:start+end], encoded) {
			return true
		}
		offset = start + end + len(endMarker)
	}
	return false
}

type claimDB struct {
	mu         sync.Mutex
	runs       map[string]*claimRun
	err        error
	releaseErr error
	sentErr    error
	renewed    chan struct{}
}

type claimRun struct {
	leaseID    string
	leaseUntil time.Time
	nextTry    time.Time
	attempts   int
	sent       bool
}

func (c *claimDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return pgconn.CommandTag{}, c.err
	}
	switch {
	case strings.HasPrefix(sql, "INSERT INTO monthly_report_runs"):
		month, id, until, at := args[0].(string), args[1].(string), args[2].(time.Time), args[3].(time.Time)
		run := c.runs[month]
		if run != nil && (run.sent || run.nextTry.After(at) || (run.leaseID != "" && run.leaseUntil.After(at))) {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		if run == nil {
			run = &claimRun{nextTry: at}
			c.runs[month] = run
		}
		run.leaseID, run.leaseUntil, run.attempts = id, until, run.attempts+1
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case strings.Contains(sql, "SET lease_until = $3"):
		run := c.runs[args[0].(string)]
		if run == nil || run.leaseID != args[1].(string) || run.sent {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		run.leaseUntil = args[2].(time.Time)
		if c.renewed != nil {
			select {
			case c.renewed <- struct{}{}:
			default:
			}
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	case strings.Contains(sql, "SET lease_id = NULL"):
		if c.releaseErr != nil {
			return pgconn.CommandTag{}, c.releaseErr
		}
		run := c.runs[args[0].(string)]
		if run == nil || run.leaseID != args[1].(string) || run.sent {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		run.leaseID, run.leaseUntil, run.nextTry = "", time.Time{}, args[2].(time.Time)
		return pgconn.NewCommandTag("UPDATE 1"), nil
	case strings.Contains(sql, "SET sent_at"):
		if c.sentErr != nil {
			return pgconn.CommandTag{}, c.sentErr
		}
		run := c.runs[args[0].(string)]
		if run == nil || run.leaseID != args[1].(string) || run.sent {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		run.sent, run.leaseID, run.leaseUntil = true, "", time.Time{}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected claim query")
	}
}

func (c *claimDB) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return claimRow{err: c.err}
	}
	var months []string
	for month, run := range c.runs {
		if !run.sent {
			months = append(months, month)
		}
	}
	sort.Strings(months)
	if len(months) == 0 {
		return claimRow{err: pgx.ErrNoRows}
	}
	month, run, at := months[0], c.runs[months[0]], args[0].(time.Time)
	return claimRow{month: month, expired: !run.leaseUntil.IsZero() && !run.leaseUntil.After(at), ready: !run.nextTry.After(at)}
}

type claimRow struct {
	month          string
	expired, ready bool
	err            error
}

func (r claimRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*string), *dest[1].(*bool), *dest[2].(*bool) = r.month, r.expired, r.ready
	return nil
}

func TestDueWindow(t *testing.T) {
	for at, want := range map[time.Time]bool{
		time.Date(2026, 11, 1, 0, 59, 0, 0, time.UTC):  false,
		time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC):   true,
		time.Date(2026, 11, 3, 23, 0, 0, 0, time.UTC):  true,
		time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC):   false,
		time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC): false,
	} {
		if Due(at) != want {
			t.Fatalf("%v", at)
		}
	}
}

func TestMailerSendsOnceAndRetriesAfterFailure(t *testing.T) {
	plan := "p"
	pool := &fakePool{main: [][]any{mainRow("Viettel", "n1", &plan, 100.0, 90.0)}}
	db := &claimDB{runs: map[string]*claimRun{}}
	var bodies []string
	fail := true
	at := now
	m := &Mailer{Reports: &Store{DB: pool, Now: func() time.Time { return now }}, DB: db, Now: func() time.Time { return at },
		Send: func(_ context.Context, build func(string) string) error {
			if fail {
				return errors.New("smtp down")
			}
			bodies = append(bodies, build("https://speedtest.example/"))
			return nil
		}}
	if err := m.RunOnce(t.Context()); err == nil || db.runs["2026-10"].leaseID != "" || !db.runs["2026-10"].nextTry.Equal(now.Add(retryDelay)) {
		t.Fatalf("failed send must be durably delayed: %v %+v", err, db.runs["2026-10"])
	}
	fail = false
	if err := m.RunOnce(t.Context()); err != nil || len(bodies) != 0 {
		t.Fatalf("retry ran before its due time: %v %d", err, len(bodies))
	}
	at = now.Add(retryDelay)
	m.Now = func() time.Time { return at }
	if err := m.RunOnce(t.Context()); err != nil || !db.runs["2026-10"].sent || len(bodies) != 1 {
		t.Fatalf("%v %+v %d", err, db.runs["2026-10"], len(bodies))
	}
	if err := m.RunOnce(t.Context()); err != nil || len(bodies) != 1 {
		t.Fatal("sent twice")
	}
	if !strings.Contains(bodies[0], "Viettel / n1-name") || !strings.Contains(bodies[0], "https://speedtest.example/api/reports/monthly?month=2026-10&format=pdf") {
		t.Fatal(bodies[0])
	}
	m.Now = func() time.Time { return time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC) }
	bodies = nil
	if err := m.RunOnce(t.Context()); err != nil || len(bodies) != 0 {
		t.Fatal("sent outside the window")
	}
}

func TestMailerRecoversWhenLeaseReleaseFails(t *testing.T) {
	db := &claimDB{runs: map[string]*claimRun{}, releaseErr: errors.New("write failed")}
	at, sends := now, 0
	m := &Mailer{Reports: &Store{DB: &fakePool{}, Now: func() time.Time { return now }}, DB: db, Now: func() time.Time { return at },
		Send: func(context.Context, func(string) string) error {
			sends++
			if sends == 1 {
				return errors.New("mail transport failed")
			}
			return nil
		}}
	if err := m.RunOnce(t.Context()); err == nil || db.runs["2026-10"].leaseID == "" {
		t.Fatalf("failed release must keep its expiring lease: %v %+v", err, db.runs["2026-10"])
	}
	if err := m.RunOnce(t.Context()); err != nil || sends != 1 {
		t.Fatalf("active lease allowed another sender: %d %v", sends, err)
	}
	db.releaseErr = nil
	at = now.Add(claimLease)
	if err := m.RunOnce(t.Context()); err != nil || !db.runs["2026-10"].sent || sends != 2 {
		t.Fatalf("expired lease did not recover: %d %+v %v", sends, db.runs["2026-10"], err)
	}
}

func TestMailerRecoversWhenSentStateWriteFails(t *testing.T) {
	db := &claimDB{runs: map[string]*claimRun{}, sentErr: errors.New("write failed")}
	at, sends := now, 0
	m := &Mailer{Reports: &Store{DB: &fakePool{}, Now: func() time.Time { return now }}, DB: db, Now: func() time.Time { return at },
		Send: func(context.Context, func(string) string) error { sends++; return nil }}
	if err := m.RunOnce(t.Context()); err == nil || db.runs["2026-10"].leaseID == "" || db.runs["2026-10"].sent {
		t.Fatalf("failed sent-state write must retain an expiring lease: %v %+v", err, db.runs["2026-10"])
	}
	if err := m.RunOnce(t.Context()); err != nil || sends != 1 {
		t.Fatalf("active lease allowed a concurrent retry: %d %v", sends, err)
	}
	db.sentErr = nil
	at = now.Add(claimLease)
	if err := m.RunOnce(t.Context()); err != nil || !db.runs["2026-10"].sent || sends != 2 {
		t.Fatalf("expired lease did not recover: %d %+v %v", sends, db.runs["2026-10"], err)
	}
}

func TestMailerRenewsLeaseWhileSending(t *testing.T) {
	base := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC)
	started := time.Now()
	nowFn := func() time.Time { return base.Add(time.Since(started)) }
	lease := 300 * time.Millisecond
	db := &claimDB{runs: map[string]*claimRun{}, renewed: make(chan struct{}, 1)}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var sends atomic.Int32
	m := &Mailer{Reports: &Store{DB: &fakePool{}, Now: nowFn}, DB: db, Now: nowFn, leaseDuration: lease,
		Send: func(context.Context, func(string) string) error {
			sends.Add(1)
			entered <- struct{}{}
			<-release
			return nil
		}}
	first := make(chan error, 1)
	go func() { first <- m.RunOnce(t.Context()) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("monthly report did not start sending")
	}
	select {
	case <-db.renewed:
	case <-time.After(time.Second):
		t.Fatal("active send did not renew its lease")
	}
	time.Sleep(lease + 50*time.Millisecond)
	if err := m.RunOnce(t.Context()); err != nil || sends.Load() != 1 {
		t.Fatalf("live delivery lease allowed a second sender: sends=%d err=%v", sends.Load(), err)
	}
	close(release)
	if err := <-first; err != nil || sends.Load() != 1 {
		t.Fatalf("first send did not complete once: sends=%d err=%v", sends.Load(), err)
	}
}

func TestMailerCancellationReleasesClaimForRetry(t *testing.T) {
	db := &claimDB{runs: map[string]*claimRun{}}
	at, sends := now, 0
	ctx, cancel := context.WithCancel(t.Context())
	m := &Mailer{Reports: &Store{DB: &fakePool{}, Now: func() time.Time { return now }}, DB: db, Now: func() time.Time { return at },
		Send: func(context.Context, func(string) string) error { sends++; cancel(); return ctx.Err() }}
	if err := m.RunOnce(ctx); err == nil || db.runs["2026-10"].leaseID != "" || !db.runs["2026-10"].nextTry.Equal(now.Add(retryDelay)) {
		t.Fatalf("cancellation must persist a retry time: %v %+v", err, db.runs["2026-10"])
	}
	at = now.Add(retryDelay)
	m.Send = func(context.Context, func(string) string) error { sends++; return nil }
	if err := m.RunOnce(t.Context()); err != nil || !db.runs["2026-10"].sent || sends != 2 {
		t.Fatalf("cancelled delivery did not retry: sends=%d run=%+v err=%v", sends, db.runs["2026-10"], err)
	}
}

func TestMailerErrorsAndLoop(t *testing.T) {
	db := &claimDB{runs: map[string]*claimRun{}, err: errors.New("db")}
	m := &Mailer{Reports: &Store{DB: &fakePool{}, Now: func() time.Time { return now }}, DB: db, Now: func() time.Time { return now }, Every: time.Millisecond,
		Send: func(context.Context, func(string) string) error { return nil }}
	if m.RunOnce(t.Context()) == nil {
		t.Fatal("claim error swallowed")
	}
	if (&Mailer{}).now().IsZero() {
		t.Fatal("default clock")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	m.Loop(ctx) // logs nothing without a logger and stops with the context
	empty := Summary(Report{Month: "2026-10"}, "")
	if !strings.Contains(empty, "No tests") || strings.Contains(empty, "http") {
		t.Fatal(empty)
	}
	m.Reports = &Store{DB: &fakePool{err: errors.New("x")}, Now: func() time.Time { return now }}
	m.DB = &claimDB{runs: map[string]*claimRun{}}
	if m.RunOnce(t.Context()) == nil {
		t.Fatal("build error swallowed")
	}
}
