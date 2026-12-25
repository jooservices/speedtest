package report

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAC1NoConfirmedOutageInExports(t *testing.T) {
	r := sample()
	r.Rows[0].Tests, r.Rows[0].Failures, r.Rows[0].DowntimeMin = 2, 1, 60
	r.Rows[0].MeasurementGapMin = new(60)
	mail := Summary(r, "")
	if strings.Contains(mail, "downtime") || !strings.Contains(mail, "measurement gap 60 min") {
		t.Errorf("mail: %s", mail)
	}
	raw, err := CSV(r)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if recs[1][15] != "60" || recs[1][column(t, "measurement_gap_minutes")] != "60" {
		t.Errorf("CSV: %s=%s", recs[0][15], recs[1][15])
	}
	pdf, err := PDF(r)
	if err != nil {
		t.Fatal(err)
	}
	if pdfHasText(pdf, "Downtime") || !pdfHasText(pdf, "Availability unknown") {
		t.Errorf("PDF labels the gap Downtime: %v", pdfHasText(pdf, "Downtime"))
	}
}

func TestAC2EvidenceWindowAndLegacyJSON(t *testing.T) {
	first := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, clock := range []time.Time{first, now, first.AddDate(0, 1, 0)} {
		db := &fakePool{main: [][]any{mainRow("ISP", "n1", nil, nil, nil)}}
		store := Store{DB: db, Now: func() time.Time { return clock }}
		got, err := store.Build(t.Context(), "2026-11", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if got.Evidence.Through.Before(got.From) || got.Evidence.Through.After(got.To) || !got.Evidence.Through.Equal(clock) {
			t.Fatalf("bad cutoff: %+v", got)
		}
		for _, args := range db.args {
			if args[1] != got.Evidence.Through {
				t.Fatalf("query cutoff %v differs from evidence %v", args[1], got.Evidence.Through)
			}
		}
		assertJSONEvidence(t, got)
	}
}

func assertJSONEvidence(t *testing.T, got Report) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"measurementGapMinutes":25`, `"downtimeMinutes":25`, `"availability":"unknown"`, `"confirmedOutageIntervals":0`, `"source":"speed_tests"`, `"scope":"node_engine"`, `"heartbeatScope":"node_all_engines"`, `"measurementIsp":"failure_time"`, `"heartbeatIsp":"ip_history_then_event"`, `"capMinutes":1440`, `"rounding":"nearest_minute_per_isp_node"`} {
		if !bytes.Contains(raw, []byte(field)) {
			t.Errorf("missing %s in %s", field, raw)
		}
	}
}

func TestAC2RepeatedBilingualEvidence(t *testing.T) {
	r := sample()
	r.Rows = append(r.Rows, Row{ISP: "Unknown ISP", Node: "n3", HeartbeatAlerts: new(1)})
	for range 2 {
		pdf, err := PDF(r)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := CSV(r)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		gap := column(t, "measurement_gap_minutes")
		if rows[2][gap] != "0" || rows[3][gap] != "" || rows[3][column(t, "heartbeat_alerts")] != "1" {
			t.Fatal("absent, zero and alert-only observations must remain distinct")
		}
		assertLegacyCSV(t, rows)
		assertEvidenceText(t, rows[1][column(t, "evidence")], pdf, Summary(r, ""))
	}
}

func assertLegacyCSV(t *testing.T, rows [][]string) {
	t.Helper()
	headers := []string{"month", "isp", "asn", "node", "plan", "advertised_down_mbps", "advertised_up_mbps", "tests", "failures",
		"avg_down_mbps", "p95_down_mbps", "avg_up_mbps", "p95_up_mbps", "delivered_percent", "worst_hours_utc", "downtime_minutes", "ip_changes", "measurement_gap_minutes"}
	if !slices.Equal(rows[0][:len(headers)], headers) || rows[3][15] != "0" || rows[3][17] != "" {
		t.Fatal("CSV compatibility: original columns and no-sample zero must survive")
	}
	note := column(t, "evidence")
	if !strings.Contains(rows[1][note], "Deprecated downtime_minutes") || strings.ContainsAny(rows[1][note], "\r\n") || rows[2][note] != "" {
		t.Fatal("expected one single-line report definition")
	}
	if rows[3][column(t, "availability")] != "unknown" || rows[3][column(t, "confirmed_outage_intervals")] != "0" {
		t.Fatal("missing per-row status")
	}
}

func assertEvidenceText(t *testing.T, csvNote string, pdf []byte, mail string) {
	t.Helper()
	for _, phrase := range []string{"Availability unknown", "Confirmed outage intervals: 0", "same node and engine", "cannot prove Internet availability", "ISP at failure", "Do not sum across engines", "IP history at alert opening", "Không cộng giữa các bộ đo", "1440 min", "nearest minute", "Chưa xác định khả năng kết nối", "1440 phút", "đến phút gần nhất", "2026-11-01T00:00:00Z"} {
		if !pdfHasText(pdf, phrase) || !strings.Contains(csvNote, phrase) || !strings.Contains(mail, phrase) {
			t.Errorf("missing shared evidence: %q", phrase)
		}
	}
}

// The SQL integration case checks the timestamps. This unit case verifies that the
// report rebuild replaces previous totals and never adds either independent count.
func TestAC3LateSnapshotReplacesGapOnly(t *testing.T) {
	// Positions follow the scan order in Store.scanRows; plan columns now come from periodSQL.
	const (
		testsCol               = 5
		failuresCol            = 6
		downtimeMinCol         = 11
		estimatedEmptySlotsCol = 12
		heartbeatAlertsCol     = 13
	)
	row := mainRow("ISP", "n1", nil, nil, nil)
	row[testsCol], row[failuresCol], row[estimatedEmptySlotsCol], row[heartbeatAlertsCol] = 3, 2, 1, 1
	db := &fakePool{main: [][]any{row}}
	store := Store{DB: db, Now: func() time.Time { return now }}
	for _, minutes := range []int{180, 150, 150} {
		row[downtimeMinCol] = minutes
		got, err := store.Build(t.Context(), "2026-10", "", "")
		if err != nil {
			t.Fatal(err)
		}
		snapshot := got.Rows[0]
		if snapshot.MeasurementGapMin == nil || *snapshot.MeasurementGapMin != minutes || snapshot.DowntimeMin != minutes {
			t.Fatalf("unexpected gap: %+v", snapshot)
		}
		if countText(snapshot.HeartbeatAlerts) != "1" || countText(snapshot.EstimatedEmptySlots) != "1" {
			t.Fatalf("lost independent observations: %+v", snapshot)
		}
	}
}

func TestAC2SummaryMissingMetrics(t *testing.T) {
	r := Report{Rows: []Row{{}, {AvgDown: new(0.0), DeliveredPct: new(0.0)}}}
	got := Summary(r, "")
	for _, want := range []string{"avg down —, delivered —,", "avg down 0.00 Mbps, delivered 0.00%,"} {
		if !strings.Contains(got, want) {
			t.Errorf("monthly summary missing %q", want)
		}
	}
}

func readExportRecords(t *testing.T, r Report) [][]string {
	t.Helper()

	raw, err := CSV(r)
	if err != nil {
		t.Fatal(err)
	}

	records, err := csv.NewReader(bytes.NewReader(raw)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}

	return records
}

func TestAC2EmptyExportKeepsEvidence(t *testing.T) {
	r := sample()
	r.Rows = nil
	records := readExportRecords(t, r)
	if len(records) != 1 {
		t.Fatalf("want 1 record, got %d", len(records))
	}
	row := records[0]
	n := len(csvHeader)
	if len(row) != n+1 || !slices.Equal(row[:n], csvHeader) {
		t.Fatalf("unexpected headers: %q", row)
	}
	extra := row[n]
	for _, want := range []string{
		"No matching records / Không có bản ghi phù hợp",
		"2026-10-01T00:00:00Z",
		"2026-11-01T00:00:00Z",
		"Availability unknown",
		"Chưa xác định khả năng kết nối",
	} {
		if !strings.Contains(extra, want) {
			t.Errorf("extra header missing %q: %q", want, extra)
		}
	}
	if strings.ContainsAny(extra, "\r\n") {
		t.Errorf("extra header contains CR/LF: %q", extra)
	}

	records = readExportRecords(t, sample())
	if len(records) != 3 || !slices.Equal(records[0], csvHeader) {
		t.Fatalf("non-empty export changed: %q", records)
	}
}
