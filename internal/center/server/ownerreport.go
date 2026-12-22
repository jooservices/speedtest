package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jooservices/speedtest/internal/center/report"
)

// OwnerReportStore builds the monthly ISP and plan report.
type OwnerReportStore interface {
	Build(ctx context.Context, month, engine, ispID string) (report.Report, error)
}

type ownerReport struct {
	store   OwnerReportStore
	limiter *nodeRateLimiter
	now     func() time.Time
}

func newOwnerReportHandler(store OwnerReportStore, auth *serverAuth) http.Handler {
	h := &ownerReport{store: store, limiter: newOwnerRateLimiter(), now: time.Now}
	return auth.requireSession(http.HandlerFunc(h.serve))
}

func ownerReportRoute(path string) bool { return path == "/api/reports/monthly" }

// ownerReportFormat is one explicit download. JSON stays the default envelope. Every download is an attachment
// the owner asked for; nothing is ever sent anywhere automatically.
type ownerReportFormat struct {
	contentType string
	prefix      string
	ext         string
	redaction   string
	render      func(report.Report) ([]byte, error)
}

var ownerReportFormats = map[string]ownerReportFormat{
	"csv":          {contentType: "text/csv; charset=utf-8", prefix: "speedtest-report", ext: "csv", render: report.CSV},
	"pdf":          {contentType: "application/pdf", prefix: "speedtest-report", ext: "pdf", render: report.PDF},
	"periods.csv":  {contentType: "text/csv; charset=utf-8", prefix: "speedtest-plan-periods", ext: "csv", render: report.PlanPeriodsCSV},
	"evidence.csv": {contentType: "text/csv; charset=utf-8", prefix: "speedtest-evidence", ext: "csv", redaction: "allowlist", render: report.EvidenceCSV},
}

func (h *ownerReport) serve(w http.ResponseWriter, r *http.Request) {
	principal, err := ownerPrincipal(r)
	if err != nil {
		writeUnauthorized(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r, http.MethodGet)
		return
	}
	if !allowRate(h.limiter, "owner:"+principal, w, r) {
		return
	}
	engine, ok := parseEngine(w, r)
	if !ok {
		return
	}
	month, format, ispID, ok := h.query(w, r)
	if !ok {
		return
	}
	data, err := h.store.Build(r.Context(), month, engine, ispID)
	if errors.Is(err, report.ErrInvalid) {
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "month must be a past or current month as YYYY-MM.")
		return
	}
	if err != nil {
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "Internal failure; safe detail only.")
		return
	}
	h.write(w, r, format, data)
}

// query reads month, format and ISP, writing a validation problem and returning false when one is wrong.
func (h *ownerReport) query(w http.ResponseWriter, r *http.Request) (month, format, ispID string, ok bool) {
	q := r.URL.Query()
	month, format, ispID = q.Get("month"), q.Get("format"), q.Get("isp")
	if month == "" {
		month = report.PreviousMonth(h.now())
	}
	if format == "" {
		format = "json"
	}
	if _, known := ownerReportFormats[format]; !known && format != "json" {
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "format must be json, csv or pdf. Downloads also accept periods.csv or evidence.csv.")
		return "", "", "", false
	}
	if ispID != "" && !idSegment.MatchString(ispID) {
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "isp must be an ISP ID.")
		return "", "", "", false
	}
	return month, format, ispID, true
}

func (h *ownerReport) write(w http.ResponseWriter, r *http.Request, format string, data report.Report) {
	out, ok := ownerReportFormats[format]
	if !ok {
		writeEnvelope(w, http.StatusOK, "Success", data)
		return
	}
	body, err := out.render(data)
	if err != nil {
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "Internal failure; safe detail only.")
		return
	}
	w.Header().Set("Content-Type", out.contentType)
	if out.redaction != "" {
		w.Header().Set("X-Report-Redaction", out.redaction)
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.%s"`, out.prefix, data.Month, out.ext))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
