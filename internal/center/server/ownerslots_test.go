package server

import (
	"context"
	"encoding/csv"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jooservices/speedtest/internal/center/ownerapi"
)

// fakeOwnerSlots adds the optional slot export to the shared results fake.
type fakeOwnerSlots struct {
	fakeOwnerResults
	q     ownerapi.SlotQuery
	calls int
	rep   ownerapi.SlotReport
	err   error
}

func (f *fakeOwnerSlots) SlotReconciliation(_ context.Context, q ownerapi.SlotQuery) (ownerapi.SlotReport, error) {
	f.calls++
	f.q = q
	return f.rep, f.err
}

func slotRecords(t *testing.T, body string) [][]string {
	t.Helper()
	if !utf8.ValidString(body) {
		t.Fatal("CSV body is not UTF-8")
	}
	recs, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatalf("CSV = %v", err)
	}
	return recs
}

func TestOwnerSlotsNeedASession(t *testing.T) {
	store := &fakeOwnerSlots{}
	rec := do(resultsHandlerFor(store), http.MethodGet, "/api/results/slots?node="+nodeID+"&engine=ookla&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z", "", nil)
	if rec.Code != http.StatusUnauthorized || store.calls != 0 {
		t.Fatalf("no session = %d, calls %d", rec.Code, store.calls)
	}
}

func TestOwnerSlotsWithoutOptionalStore(t *testing.T) {
	rec := do(resultsHandlerFor(&fakeOwnerResults{}), http.MethodGet, "/api/results/slots?node="+nodeID+"&engine=ookla&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z", "", ownerRead)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("store without slots = %d", rec.Code)
	}
}

func TestOwnerSlotsRejectQueriesStrictly(t *testing.T) {
	const window = "&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z"
	for _, path := range []string{
		"/api/results/slots",
		"/api/results/slots?node=" + nodeID + "&node=" + nodeID + "&engine=ookla" + window,
		"/api/results/slots?node=" + nodeID + "&engine=ookla&engine=librespeed" + window,
		"/api/results/slots?node=" + nodeID + "&engine=ookla&extra=1" + window,
		"/api/results/slots?node=" + nodeID + "&extra=ookla" + window,
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=2026-01-01T00:00:00Z",
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=2026-01-01&to=2026-01-02",
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=yesterday&to=2026-01-01T01:00:00Z",
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=2026-01-01T07:00:00+07:00&to=2026-01-01T01:00:00Z",
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=2026-01-01T00:00:00Z&to=%zz",
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=2026-01-01T00:00:00.0000000001Z&to=2026-01-01T01:00:00Z",
		"/api/results/slots?node=" + nodeID + "&engine=ookla&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00.0000000001Z",
	} {
		store := &fakeOwnerSlots{}
		rec := do(resultsHandlerFor(store), http.MethodGet, path, "", ownerRead)
		if rec.Code != http.StatusUnprocessableEntity || store.calls != 0 || strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
			t.Errorf("%s = %d, calls %d, type %q", path, rec.Code, store.calls, rec.Header().Get("Content-Type"))
		}
	}
}

func TestOwnerSlotsStoreErrorsBeforeCSV(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{
		{ownerapi.ErrInvalid, http.StatusUnprocessableEntity},
		{ownerapi.ErrNotFound, http.StatusNotFound},
		{errors.New("pg secret detail"), http.StatusInternalServerError},
	} {
		store := &fakeOwnerSlots{err: tc.err}
		rec := do(resultsHandlerFor(store), http.MethodGet, "/api/results/slots?node="+nodeID+"&engine=ookla&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z", "", ownerRead)
		body := rec.Body.String()
		if rec.Code != tc.code || store.calls != 1 || strings.Contains(body, "pg secret") || strings.Contains(body, "record,node") ||
			strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || rec.Header().Get("Content-Disposition") != "" {
			t.Errorf("%v = %d %q", tc.err, rec.Code, body)
		}
	}
}

func TestOwnerSlotsCSV(t *testing.T) {
	ict := time.FixedZone("ICT", 7*3600)
	store := &fakeOwnerSlots{rep: ownerapi.SlotReport{
		Node: nodeID, Engine: "ookla", GraceMinutes: 10, HistoryComplete: true, Expected: 2,
		From:   time.Date(2026, 1, 1, 7, 0, 0, 123456000, ict),
		To:     time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC),
		Totals: [6]int{1, 0, 0, 0, 1, 0},
		Rows: []ownerapi.SlotRow{
			{Due: time.Date(2026, 1, 1, 7, 0, 0, 123456000, ict), Revision: "1.0", Category: ownerapi.SlotCategories[0]},
			{Due: time.Date(2026, 1, 1, 7, 30, 0, 1000, ict), Revision: "1.0", Category: ownerapi.SlotCategories[4]},
		},
	}}
	rec := do(resultsHandlerFor(store), http.MethodGet, "/api/results/slots?node="+nodeID+"&engine=ookla&from=2026-01-01T07:00:00.123456%2B07:00&to=2026-01-01T01:00:00Z", "", ownerRead)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/csv; charset=utf-8" || !strings.Contains(rec.Header().Get("Content-Disposition"), nodeID) {
		t.Fatalf("export = %d %v", rec.Code, rec.Header())
	}
	if want := time.Date(2026, 1, 1, 0, 0, 0, 123456000, time.UTC); !store.q.From.Equal(want) || store.q.Node != nodeID || store.q.Engine != "ookla" {
		t.Fatalf("query = %+v", store.q)
	}
	recs := slotRecords(t, rec.Body.String())
	checkSlotCSVRecords(t, recs, store.rep.Rows)
}

func checkSlotCSVRecords(t *testing.T, recs [][]string, rows []ownerapi.SlotRow) {
	t.Helper()
	header := []string{"record", "node", "engine", "window_from", "window_to", "grace_minutes", "history_complete", "expected"}
	header = append(append(header, ownerapi.SlotCategories[:]...), "due", "revision", "category")
	if len(ownerapi.SlotCategories) != 6 || len(recs) != 4 || !slices.Equal(recs[0], header) {
		t.Fatalf("records = %q", recs)
	}
	cells := []string{nodeID, "ookla", "2026-01-01T00:00:00.123456Z", "2026-01-01T01:00:00Z", "10", "true"}
	summary := append(append([]string{"summary"}, cells...), "2", "1", "0", "0", "0", "1", "0", "", "", "")
	if !slices.Equal(recs[1], summary) {
		t.Fatalf("summary = %q", recs[1])
	}
	blank := []string{"", "", "", "", "", "", ""}
	for i, due := range []string{"2026-01-01T00:00:00.123456Z", "2026-01-01T00:30:00.000001Z"} {
		want := append(append(append([]string{"slot"}, cells...), blank...), due, "1.0", rows[i].Category)
		if !slices.Equal(recs[2+i], want) {
			t.Errorf("slot %d = %q", i, recs[2+i])
		}
	}
}

func TestOwnerSlotsCSVWithoutSchedule(t *testing.T) {
	store := &fakeOwnerSlots{rep: ownerapi.SlotReport{Node: nodeID, Engine: "librespeed", GraceMinutes: 10,
		From: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)}}
	rec := do(resultsHandlerFor(store), http.MethodGet, "/api/results/slots?node="+nodeID+"&engine=librespeed&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z", "", ownerRead)
	recs := slotRecords(t, rec.Body.String())
	if rec.Code != http.StatusOK || len(recs) != 2 || recs[1][0] != "summary" || recs[1][6] != "false" || recs[1][7] != "0" {
		t.Fatalf("empty export = %d %q", rec.Code, recs)
	}
	if totals := recs[1][8:14]; !slices.Equal(totals, []string{"0", "0", "0", "0", "0", "0"}) {
		t.Fatalf("totals = %q", totals)
	}
}
