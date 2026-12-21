//go:build integration

package report_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/report"
)

const (
	evidenceNode = "00000000-0000-4000-8000-000000000251"
	otherNode    = "00000000-0000-4000-8000-000000000252"
	unknownIP    = "192.0.2.251"
)

func evidenceFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *report.Store {
	t.Helper()
	reportNode(t, ctx, pool, evidenceNode, "gap")
	reportNode(t, ctx, pool, otherNode, "other")
	mustExec(t, ctx, pool, `INSERT INTO ip_addresses(ip) VALUES ($1::inet)`, unknownIP)
	mustExec(t, ctx, pool, `INSERT INTO schedules(node_id,interval_minutes,updated_at) VALUES ($1,60,'2026-10-31T23:00Z')`, evidenceNode)
	mustExec(t, ctx, pool, `INSERT INTO engine_schedules(node_id,engine,interval_minutes) VALUES ($1,'ookla',60)`, evidenceNode)
	return &report.Store{DB: pool, Now: func() time.Time { return time.Date(2026, 11, 4, 14, 0, 0, 0, time.UTC) }}
}

func buildEvidence(t *testing.T, ctx context.Context, s *report.Store, engine string) report.Report {
	t.Helper()
	got, err := s.Build(ctx, "2026-11", engine, "")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Partial || !got.Evidence.Through.Equal(s.Now()) || got.Evidence.Availability != "unknown" || got.Evidence.ConfirmedOutageIntervals != 0 {
		t.Fatalf("unexpected partial report evidence: %+v", got.Evidence)
	}
	return got
}

func TestAC1FailedTestWithHeartbeatContactIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	reportResult(t, ctx, pool, 1, evidenceNode, "2026-11-04T10:00:00Z", "failed", nil, "", nil)
	// Heartbeat persistence updates last_seen_at in place. Replay 60 contacts without keeping a synthetic history.
	start := s.Now().Add(-4 * time.Hour)
	for i := range 60 {
		mustExec(t, ctx, pool, `UPDATE nodes SET last_seen_at=$2 WHERE id=$1`, evidenceNode, start.Add(time.Duration(i)*time.Minute+30*time.Second))
	}
	reportResult(t, ctx, pool, 2, evidenceNode, "2026-11-04T11:00:00Z", "ok", unknownIP, unknownIP, 100.0)
	got := buildEvidence(t, ctx, s, "")
	row := rowFor(t, got, nil, evidenceNode)
	if row.Tests != 2 || row.Failures != 1 || row.DowntimeMin != 60 || row.MeasurementGapMin == nil || *row.MeasurementGapMin != 60 {
		t.Fatalf("failure and gap: %+v", row)
	}
	if row.HeartbeatAlerts != nil || row.EstimatedEmptySlots == nil || *row.EstimatedEmptySlots != 0 {
		t.Fatalf("independent signals: %+v", row)
	}
}

func TestAC2PartialReportBoundariesIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	reportResult(t, ctx, pool, 1, evidenceNode, "2026-10-31T23:59:59Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 2, evidenceNode, "2026-11-01T00:00:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 3, evidenceNode, "2026-11-04T13:59:30Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 4, evidenceNode, "2026-11-04T14:00:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 5, evidenceNode, "2026-11-04T15:00:00Z", "ok", unknownIP, unknownIP, 100.0)
	got := buildEvidence(t, ctx, s, "ookla")
	row := rowFor(t, got, nil, evidenceNode)
	if row.Tests != 2 || row.ISP != "Unknown ISP" || row.MeasurementGapMin == nil || *row.MeasurementGapMin != 1441 {
		t.Fatalf("one day cap, 30 seconds rounded once, exclusive cutoff: %+v", row)
	}
	if !reflect.DeepEqual(got, buildEvidence(t, ctx, s, "ookla")) {
		t.Fatal("same snapshot returned different report")
	}
}

func TestAC3IndependentSignalsAndLateResultsIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	reportResult(t, ctx, pool, 1, evidenceNode, "2026-11-04T10:00:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 2, evidenceNode, "2026-11-04T11:00:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 3, evidenceNode, "2026-11-04T13:00:00Z", "ok", unknownIP, unknownIP, 100.0)
	reportResult(t, ctx, pool, 4, evidenceNode, "2026-11-04T10:03:00Z", "ok", unknownIP, unknownIP, 100.0)
	mustExec(t, ctx, pool, `UPDATE results SET engine='librespeed' WHERE ts='2026-11-04T10:03Z'`)
	mustExec(t, ctx, pool, `INSERT INTO alert_events(id,node_id,severity,ts,resolved_at,title,event_key) VALUES
 (gen_random_uuid(),$1,'crit','2026-11-04T10:05Z',NULL,'open','node.offline'),
 (gen_random_uuid(),$1,'crit','2026-11-04T10:05Z',NULL,'second rule','node.offline'),
 (gen_random_uuid(),$2,'crit','2026-11-04T10:05Z','2026-11-04T10:05Z','resolved','node.offline')`, evidenceNode, otherNode)
	got := buildEvidence(t, ctx, s, "")
	other := rowFor(t, got, nil, otherNode)
	if other.Tests != 0 || other.MeasurementGapMin != nil || other.HeartbeatAlerts == nil || *other.HeartbeatAlerts != 1 {
		t.Fatalf("alert without tests: %+v", other)
	}
	assertIndependentSignals(t, got, 180, 1)
	reportResult(t, ctx, pool, 5, evidenceNode, "2026-11-04T10:30:00Z", "ok", unknownIP, unknownIP, 100.0)
	mustExec(t, ctx, pool, `UPDATE results SET manual=true WHERE ts='2026-11-04T10:30Z'`)
	assertIndependentSignals(t, buildEvidence(t, ctx, s, ""), 150, 1)
	reportResult(t, ctx, pool, 6, evidenceNode, "2026-11-04T12:00:00Z", "ok", unknownIP, unknownIP, 100.0)
	assertIndependentSignals(t, buildEvidence(t, ctx, s, ""), 90, 0)
	mustExec(t, ctx, pool, `UPDATE engine_schedules SET revision=revision+1 WHERE node_id=$1`, evidenceNode)
	if rowFor(t, buildEvidence(t, ctx, s, ""), nil, evidenceNode).EstimatedEmptySlots != nil {
		t.Fatal("revised schedules cannot reconstruct past slots")
	}
}

func assertIndependentSignals(t *testing.T, r report.Report, minutes, slots int) {
	t.Helper()
	row := rowFor(t, r, nil, evidenceNode)
	if row.Failures != 2 || row.MeasurementGapMin == nil || *row.MeasurementGapMin != minutes || row.DowntimeMin != minutes {
		t.Fatalf("gap, want %d: %+v", minutes, row)
	}
	if row.EstimatedEmptySlots == nil || *row.EstimatedEmptySlots != slots || row.HeartbeatAlerts == nil || *row.HeartbeatAlerts != 1 {
		t.Fatalf("want %d empty slots, 1 alert: %+v", slots, row)
	}
}

// Exercise the actual offline producer. Its event keeps the last linked result's
// ISP, while the report can also see a more recent IP transition.
func TestAC3HeartbeatAttributionAcrossEnginesIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	const previous = "20000000-0000-4000-8000-000000000251"
	const current = "20000000-0000-4000-8000-000000000252"
	mustExec(t, ctx, pool, `INSERT INTO isps(id,asn,organisation,name) VALUES
 ($1,64501,'Previous','Previous'),($2,64502,'Current','Current')`, previous, current)
	reportIP(t, ctx, pool, "203.0.113.71", previous)
	reportIP(t, ctx, pool, "203.0.113.72", current)
	reportResult(t, ctx, pool, 10, evidenceNode, "2026-11-04T08:00:00Z", "ok", "203.0.113.71", "203.0.113.71", 100.0)
	reportHistory(t, ctx, pool, evidenceNode, "2026-11-04T09:00:00Z", "203.0.113.71", "203.0.113.72", previous, current)
	reportResult(t, ctx, pool, 11, evidenceNode, "2026-11-04T09:30:00Z", "failed", nil, "", nil)
	openAndRepeatOffline(t, ctx, pool, s.Now(), previous)
	for _, engine := range []string{"", "ookla", "librespeed"} {
		got, err := s.Build(ctx, "2026-11", engine, current)
		if err != nil || len(got.Rows) != 1 {
			t.Fatalf("engine %q, current ISP: %v %+v", engine, err, got.Rows)
		}
		assertHeartbeatRow(t, got.Rows[0], engine)
	}
	before, err := s.Build(ctx, "2026-11", "", previous)
	if err != nil || len(before.Rows) != 1 || before.Rows[0].HeartbeatAlerts != nil {
		t.Fatalf("prior ISP: %v %+v", err, before.Rows)
	}
	reportHistory(t, ctx, pool, evidenceNode, "2026-11-04T10:30:00Z", "203.0.113.72", unknownIP, current, nil)
	unknown := rowFor(t, buildEvidence(t, ctx, s, ""), nil, evidenceNode)
	if unknown.HeartbeatAlerts == nil || *unknown.HeartbeatAlerts != 1 {
		t.Fatalf("unresolved IP inherited a stale ISP: %+v", unknown)
	}
}

func openAndRepeatOffline(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cutoff time.Time, previous string) {
	t.Helper()
	mustExec(t, ctx, pool, `UPDATE nodes SET last_seen_at='2026-11-04T08:00Z' WHERE id=$1`, evidenceNode)
	mustExec(t, ctx, pool, `INSERT INTO notification_event_settings(event_key,enabled,severity,channels,thresholds,cooldown_seconds,repeat_seconds)
 VALUES('node.offline',true,'crit',ARRAY['email'],'{}',300,60)`)
	clock := cutoff.Add(-2 * time.Hour)
	store := alerts.Store{DB: pool, Now: func() time.Time { return clock }}
	for range 2 {
		if err := store.EvaluateOffline(ctx); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(61 * time.Second)
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM alert_events WHERE node_id=$1 AND isp_id=$2 AND event_key='node.offline'`, evidenceNode, previous).Scan(&events); err != nil || events != 2 {
		t.Fatalf("producer should write opening and reminder under prior ISP: %v, count %d", err, events)
	}
}

func assertHeartbeatRow(t *testing.T, row report.Row, engine string) {
	t.Helper()
	if row.HeartbeatAlerts == nil || *row.HeartbeatAlerts != 1 {
		t.Fatalf("engine %q: %+v", engine, row)
	}
	if engine == "librespeed" {
		if row.Tests != 0 || row.MeasurementGapMin != nil {
			t.Fatalf("other engine inherited a test: %+v", row)
		}
	} else if row.Failures != 1 || row.MeasurementGapMin == nil || *row.MeasurementGapMin != 270 {
		t.Fatalf("wrong engine scope: %+v", row)
	}
}

func TestAC3MissingScheduleHistoryIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	reportResult(t, ctx, pool, 1, evidenceNode, "2026-11-04T10:00:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 2, evidenceNode, "2026-11-04T12:00:00Z", "failed", nil, "", nil)
	for _, update := range []string{
		`UPDATE schedules SET updated_at='2026-12-01T00:00Z'`,
		`UPDATE schedules SET updated_at='2026-10-01T00:00Z',enabled=false`,
		`DELETE FROM schedules`,
	} {
		mustExec(t, ctx, pool, update)
		got := rowFor(t, buildEvidence(t, ctx, s, ""), nil, evidenceNode)
		if got.EstimatedEmptySlots != nil || got.MeasurementGapMin == nil || *got.MeasurementGapMin != 240 {
			t.Fatalf("unknown schedule must leave the speed-test gap intact: %+v", got)
		}
	}
}

func TestAC3ReopeningReminderDoesNotAddHeartbeatIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	isp := "20000000-0000-4000-8000-000000000251"
	mustExec(t, ctx, pool, `INSERT INTO isps(id,asn,organisation,name) VALUES ($1,64501,'Provider','Provider')`, isp)
	reportIP(t, ctx, pool, "203.0.113.71", isp)
	reportResult(t, ctx, pool, 1, evidenceNode, "2026-11-04T08:00:00Z", "ok", "203.0.113.71", "203.0.113.71", 100.0)
	openAndRepeatOffline(t, ctx, pool, s.Now(), isp)
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM alert_events
 WHERE node_id=$1 AND event_key='node.offline' AND detail='Node remains offline.'`, evidenceNode).Scan(&id); err != nil {
		t.Fatal(err)
	}
	store := alerts.Store{DB: pool, Now: s.Now}
	event, tag, err := store.GetEvent(ctx, id)
	if err != nil || !event.Acked {
		t.Fatalf("expected acknowledged reminder: %v", err)
	}
	for _, ack := range []bool{false, true} {
		event, tag, err = store.Acknowledge(ctx, id, ack, tag)
		if err != nil || event.Acked != ack {
			t.Fatalf("set reminder acknowledgement %v: %v", ack, err)
		}
		r := rowFor(t, buildEvidence(t, ctx, s, ""), &isp, evidenceNode)
		if r.HeartbeatAlerts == nil || *r.HeartbeatAlerts != 1 {
			t.Fatalf("reminder acked=%v should keep one opening: %+v", ack, r)
		}
	}
}

func TestAC2SumSecondsBeforeRoundingIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := evidenceFixture(t, ctx, pool)
	start := s.Now().Add(-time.Hour)
	for i := range 6 {
		at := start.Add(time.Duration(i) * 65 * time.Second)
		reportResult(t, ctx, pool, i+1, evidenceNode, at.Format(time.RFC3339), "failed", unknownIP, unknownIP, nil)
	}
	reportResult(t, ctx, pool, 7, evidenceNode, start.Add(390*time.Second).Format(time.RFC3339), "ok", unknownIP, unknownIP, 100.0)
	r := rowFor(t, buildEvidence(t, ctx, s, ""), nil, evidenceNode)
	if r.Failures != 6 || r.MeasurementGapMin == nil || *r.MeasurementGapMin != 7 || r.DowntimeMin != 7 {
		t.Fatalf("6 × 65 seconds must round from 6.5 to 7 minutes: %+v", r)
	}
}
