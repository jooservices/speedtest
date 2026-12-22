package report

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
)

var csvHeader = []string{"month", "isp", "asn", "node", "plan", "advertised_down_mbps", "advertised_up_mbps", "tests", "failures",
	"avg_down_mbps", "p95_down_mbps", "avg_up_mbps", "p95_up_mbps", "delivered_percent", "worst_hours_utc", "downtime_minutes", "ip_changes", "measurement_gap_minutes",
	"estimated_empty_slots", "heartbeat_alerts", "availability", "confirmed_outage_intervals", "evidence",
	"plan_coverage", "matched_plan_tests", "unmatched_plan_tests", "plan_periods", "plan_history", "timezone"}

// safeCell stops a spreadsheet from running a name that starts with a formula character as a formula.
func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func num(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatFloat(*v, 'f', 2, 64)
}

func hours(h []int) string {
	parts := make([]string, len(h))
	for i, v := range h {
		parts[i] = fmt.Sprintf("%02d", v)
	}
	return strings.Join(parts, " ")
}

func planName(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// csvRecord keeps the original columns in order and appends the JOOST-252 plan history summary.
// Period detail lives in PlanPeriodsCSV and EvidenceCSV, so no row here is ever split or repeated.
func csvRecord(r Report, row Row, note string) []string {
	return []string{r.Month, safeCell(row.ISP), strconv.FormatInt(row.ASN, 10), safeCell(row.Node), safeCell(planName(row.Plan)),
		num(row.AdvertisedDown), num(row.AdvertisedUp), strconv.Itoa(row.Tests), strconv.Itoa(row.Failures),
		num(row.AvgDown), num(row.P95Down), num(row.AvgUp), num(row.P95Up), num(row.DeliveredPct),
		hours(row.WorstHours), strconv.Itoa(row.DowntimeMin), strconv.Itoa(row.IPChanges), countCell(row.MeasurementGapMin),
		countCell(row.EstimatedEmptySlots), countCell(row.HeartbeatAlerts), r.Evidence.Availability, strconv.Itoa(r.Evidence.ConfirmedOutageIntervals), note,
		safeCell(row.PlanCoverage), strconv.Itoa(matchedPlanTests(row)), strconv.Itoa(row.UnmatchedTests), strconv.Itoa(len(row.PlanPeriods)),
		safeCell(r.PlanHistory), exportTimezone}
}

// CSV renders the report as RFC 4180 CSV.
func CSV(r Report) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	// Keep the original 17 columns, including the numeric alias for old readers.
	// The report-wide bilingual definition appears once, on the first data row or in a trailing header for an empty report.
	note := "Deprecated downtime_minutes: use measurement_gap_minutes. Cột downtime_minutes đã cũ, hãy dùng measurement_gap_minutes. " + strings.ReplaceAll(r.evidenceNote(), "\n", " ")
	headers := csvHeader
	if len(r.Rows) == 0 {
		headers = append(headers[:len(headers):len(headers)], "No matching records / Không có bản ghi phù hợp: "+note)
	}
	if err := w.Write(headers); err != nil {
		return nil, err
	}
	for _, row := range r.Rows {
		rec := csvRecord(r, row, note)
		note = ""
		if err := w.Write(rec); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}
