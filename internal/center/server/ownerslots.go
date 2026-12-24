package server

import (
	"context"
	"encoding/csv"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jooservices/speedtest/internal/center/ownerapi"
)

// OwnerSlotStore is the optional slot reconciliation export. It is kept apart from
// OwnerResultsStore so stores and mocks without it keep compiling; they answer 404.
type OwnerSlotStore interface {
	SlotReconciliation(ctx context.Context, q ownerapi.SlotQuery) (ownerapi.SlotReport, error)
}

// slotParams are the only query parameters the slot export accepts, each exactly once.
var slotParams = map[string]bool{"node": true, "engine": true, "from": true, "to": true}

// slotCSVHeader is the fixed column order: a summary record first, then one record per due slot.
var slotCSVHeader = append(append([]string{"record", "node", "engine", "window_from", "window_to", "grace_minutes", "history_complete", "expected"},
	ownerapi.SlotCategories[:]...), "due", "revision", "category")

func (h *ownerResults) slotsCSV(w http.ResponseWriter, r *http.Request) {
	store, ok := h.store.(OwnerSlotStore)
	if !ok {
		writeNotFoundProblem(w, r)
		return
	}
	q, err := slotQuery(r.URL.RawQuery)
	if err != nil {
		writeOwnerError(w, r, err)
		return
	}
	rep, err := store.SlotReconciliation(r.Context(), q)
	if err != nil {
		writeOwnerError(w, r, err)
		return
	}
	writeSlotCSV(w, rep)
}

// slotQuery parses node, engine, from and to; the store checks their values against its own clock.
func slotQuery(raw string) (ownerapi.SlotQuery, error) {
	values, err := url.ParseQuery(raw)
	if err != nil || len(values) != len(slotParams) {
		return ownerapi.SlotQuery{}, ownerapi.ErrInvalid
	}
	for name, v := range values {
		if !slotParams[name] || len(v) != 1 {
			return ownerapi.SlotQuery{}, ownerapi.ErrInvalid
		}
	}
	from, errFrom := parseSlotBound(values.Get("from"))
	to, errTo := parseSlotBound(values.Get("to"))
	if errFrom != nil || errTo != nil {
		return ownerapi.SlotQuery{}, ownerapi.ErrInvalid
	}
	return ownerapi.SlotQuery{Node: values.Get("node"), Engine: values.Get("engine"), From: from, To: to}, nil
}

// parseSlotBound checks the original fractional seconds before time.Parse truncates them.
func parseSlotBound(value string) (time.Time, error) {
	if fraction := strings.IndexAny(value, ".,"); fraction >= 0 {
		if zone := strings.IndexAny(value[fraction+1:], "Z+-"); zone > 6 {
			return time.Time{}, ownerapi.ErrInvalid
		}
	}
	return time.Parse(time.RFC3339, value)
}

// writeSlotCSV writes a report the store has fully read and committed.
func writeSlotCSV(w http.ResponseWriter, rep ownerapi.SlotReport) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="speedtest-slots-`+rep.Node+`-`+rep.Engine+`.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	out := csv.NewWriter(w)
	cells := slotCells(rep)
	_ = out.Write(slotCSVHeader)
	_ = out.Write(slotSummaryRecord(cells, rep))
	for _, row := range rep.Rows {
		if out.Write(slotRowRecord(cells, row)) != nil {
			break
		}
	}
	out.Flush()
	if out.Error() != nil {
		// The status line is already sent; cut the connection so the client sees an incomplete download.
		panic(http.ErrAbortHandler)
	}
}

// slotCells are the node, engine, window, grace and completeness columns every record repeats.
func slotCells(rep ownerapi.SlotReport) []string {
	return []string{rep.Node, rep.Engine, slotTime(rep.From), slotTime(rep.To), strconv.Itoa(rep.GraceMinutes), strconv.FormatBool(rep.HistoryComplete)}
}

func slotSummaryRecord(cells []string, rep ownerapi.SlotReport) []string {
	rec := append(append([]string{"summary"}, cells...), strconv.Itoa(rep.Expected))
	for _, n := range rep.Totals {
		rec = append(rec, strconv.Itoa(n))
	}
	return append(rec, "", "", "")
}

func slotRowRecord(cells []string, row ownerapi.SlotRow) []string {
	rec := append([]string{"slot"}, cells...)
	rec = append(rec, make([]string, 1+len(ownerapi.SlotCategories))...)
	return append(rec, slotTime(row.Due), row.Revision, row.Category)
}

// slotTime keeps the microseconds PostgreSQL stores; RFC3339 alone would drop them.
func slotTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
