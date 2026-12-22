package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/report"
)

// ac3ReportStore returns synthetic data only. Names that start with formula characters prove the owner guard.
type ac3ReportStore struct{}

func (ac3ReportStore) Build(_ context.Context, month, _, _ string) (report.Report, error) {
	v := 87.456
	return report.Report{Month: month, Rows: []report.Row{{
		ISP: "=PrivateMarker ISP", NodeID: "privatemarker-node-id", Node: "@privatemarker-node", ASN: 64512,
		Tests: 12, Failures: 1, AvgDown: &v, PlanCoverage: "privatemarker",
		PlanPeriods: []report.PlanPeriod{{Quality: "privatemarker", Engine: "privatemarker", Tests: 12, Failures: 1}},
	}}}, nil
}

func ac3OwnerReport() *ownerReport {
	return &ownerReport{store: ac3ReportStore{}, limiter: newOwnerRateLimiter(), now: time.Now}
}

func ac3Request(format string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/api/reports/monthly?month=2026-10&format="+url.QueryEscape(format), nil)
}

func ac3Write(t *testing.T, h *ownerReport, format string) *httptest.ResponseRecorder {
	t.Helper()
	data, err := h.store.Build(context.Background(), "2026-10", "", "")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.write(rec, ac3Request(format), format, data)
	return rec
}

func TestAC3ExportsRequireSession(t *testing.T) {
	h := newNodeHandler(Options{OwnerReport: ac3ReportStore{}})
	for name := range ownerReportFormats {
		rec := do(h, http.MethodGet, "/api/reports/monthly?month=2026-10&format="+url.QueryEscape(name), "", nil)
		if rec.Code != http.StatusUnauthorized || strings.Contains(strings.ToLower(rec.Body.String()), "privatemarker") {
			t.Fatalf("%s without session: code=%d", name, rec.Code)
		}
	}
}

func ac3CheckAttachment(t *testing.T, name string, f ownerReportFormat, rec *httptest.ResponseRecorder) {
	t.Helper()
	hd := rec.Header()
	cd := hd.Get("Content-Disposition")
	file := f.prefix + "-2026-10." + f.ext
	if rec.Code != http.StatusOK || !strings.HasPrefix(hd.Get("Content-Type"), f.contentType) {
		t.Errorf("%s: code=%d type=%q", name, rec.Code, hd.Get("Content-Type"))
	}
	if !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, file) || hd.Get("Cache-Control") != "no-store" {
		t.Errorf("%s: disposition=%q cache=%q", name, cd, hd.Get("Cache-Control"))
	}
}

func TestAC3ExportAttachmentHeaders(t *testing.T) {
	h := ac3OwnerReport()
	for name, f := range ownerReportFormats {
		ac3CheckAttachment(t, name, f, ac3Write(t, h, name))
	}
}

func TestAC3EvidenceResponseIsRedacted(t *testing.T) {
	h := ac3OwnerReport()
	ev := strings.ToLower(ac3Write(t, h, "evidence.csv").Body.String())
	for _, s := range []string{"privatemarker", "64512", "isp"} {
		if strings.Contains(ev, s) {
			t.Errorf("evidence response contains %q", s)
		}
	}
	owner := ac3Write(t, h, "periods.csv").Body.String()
	for _, want := range []string{"'=PrivateMarker ISP", "'@privatemarker-node"} {
		if !strings.Contains(owner, want) {
			t.Errorf("owner periods response lacks formula-guarded %q", want)
		}
	}
}

func TestAC3RejectsUnknownFormat(t *testing.T) {
	h := ac3OwnerReport()
	for _, format := range []string{"xlsx", "evidence", "EVIDENCE.CSV", "evidence.csv ", "periods.csv/../csv", "privatemarker"} {
		rec := httptest.NewRecorder()
		if _, _, _, ok := h.query(rec, ac3Request(format)); ok || rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("format %q accepted: ok=%v code=%d", format, ok, rec.Code)
		}
	}
}
