//go:build integration

package report_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

var (
	ooklaSinceProven = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	ooklaSinceStale  = time.Date(2026, 11, 4, 11, 0, 0, 0, time.UTC)
)

// secondaryOoklaFixture makes LibreSpeed primary while its mirror equals the Ookla row's revision,
// interval and offset. A slot can therefore only come from the Ookla row's own valid-since evidence.
func secondaryOoklaFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *report.Store {
	t.Helper()
	s := evidenceFixture(t, ctx, pool)
	mustExec(t, ctx, pool, `INSERT INTO engine_schedules(node_id,engine,interval_minutes) VALUES ($1,'librespeed',60)`, evidenceNode)
	mustExec(t, ctx, pool, `UPDATE nodes SET installed_engines=ARRAY['ookla','librespeed'],primary_engine='librespeed' WHERE id=$1`, evidenceNode)
	mustExec(t, ctx, pool, `UPDATE schedules s SET revision=e.revision FROM engine_schedules e WHERE e.node_id=s.node_id AND e.engine='ookla' AND s.node_id=$1`, evidenceNode)
	mustExec(t, ctx, pool, `UPDATE engine_schedules SET valid_since=NULL WHERE node_id=$1 AND engine='ookla'`, evidenceNode)
	reportResult(t, ctx, pool, 1, evidenceNode, "2026-11-04T10:00:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 2, evidenceNode, "2026-11-04T12:00:00Z", "failed", nil, "", nil)
	return s
}

func setOoklaSince(t *testing.T, ctx context.Context, pool *pgxpool.Pool, since *time.Time) {
	t.Helper()
	mustExec(t, ctx, pool, `UPDATE engine_schedules SET valid_since=$2 WHERE node_id=$1 AND engine='ookla'`, evidenceNode, since)
}

func ooklaSlots(t *testing.T, ctx context.Context, s *report.Store) *int {
	t.Helper()
	row := rowFor(t, buildEvidence(t, ctx, s, "ookla"), nil, evidenceNode)
	if row.Failures != 2 || row.MeasurementGapMin == nil || *row.MeasurementGapMin != 240 {
		t.Fatalf("schedule evidence must not change the speed-test gap: %+v", row)
	}
	return row.EstimatedEmptySlots
}

func assertOoklaSlots(t *testing.T, ctx context.Context, s *report.Store, want int) {
	t.Helper()
	if got := ooklaSlots(t, ctx, s); got == nil || *got != want {
		t.Fatalf("want %d secondary Ookla slots, got %v", want, got)
	}
}

func assertNoOoklaSlots(t *testing.T, ctx context.Context, s *report.Store, why string) {
	t.Helper()
	if got := ooklaSlots(t, ctx, s); got != nil {
		t.Fatalf("%s: want unknown slots, got %d", why, *got)
	}
}

func assertSinceReturns(t *testing.T, ctx context.Context, pool *pgxpool.Pool, node, sql string) {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(ctx, sql, node).Scan(&ok); err != nil || !ok {
		t.Fatalf("valid-since mismatch (%v): %s", err, sql)
	}
}

func TestSecondaryOoklaScheduleEvidenceIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := secondaryOoklaFixture(t, ctx, pool)
	assertNoOoklaSlots(t, ctx, s, "migrated row without valid-since")
	setOoklaSince(t, ctx, pool, &ooklaSinceStale)
	assertNoOoklaSlots(t, ctx, s, "revision took effect after the first result")
	setOoklaSince(t, ctx, pool, &ooklaSinceProven)
	assertOoklaSlots(t, ctx, s, 1)
	reportResult(t, ctx, pool, 3, evidenceNode, "2026-11-04T10:10:00Z", "failed", nil, "", nil)
	reportResult(t, ctx, pool, 4, evidenceNode, "2026-11-04T12:10:00Z", "failed", nil, "", nil)
	mustExec(t, ctx, pool, `UPDATE results SET engine='librespeed' WHERE ts IN ('2026-11-04T10:10Z','2026-11-04T12:10Z')`)
	assertOoklaSlots(t, ctx, s, 1)
	if got := rowFor(t, buildEvidence(t, ctx, s, ""), nil, evidenceNode); got.EstimatedEmptySlots != nil {
		t.Fatalf("LibreSpeed slots are never estimated: %+v", got)
	}
}

func TestSecondaryOoklaScheduleChangeIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	s := secondaryOoklaFixture(t, ctx, pool)
	assertSinceReturns(t, ctx, pool, otherNode, `INSERT INTO engine_schedules(node_id,engine) VALUES ($1,'librespeed') RETURNING valid_since=now()`)
	setOoklaSince(t, ctx, pool, &ooklaSinceProven)
	assertSinceReturns(t, ctx, pool, evidenceNode, `UPDATE engine_schedules SET enabled=enabled,offset_minutes=offset_minutes WHERE node_id=$1 AND engine='ookla' RETURNING valid_since='2026-11-01T00:00Z'::timestamptz`)
	assertSinceReturns(t, ctx, pool, evidenceNode, `UPDATE engine_schedules SET interval_minutes=30 WHERE node_id=$1 AND engine='ookla' RETURNING valid_since=now()`)
	setOoklaSince(t, ctx, pool, &ooklaSinceProven)
	assertOoklaSlots(t, ctx, s, 3)
	assertSinceReturns(t, ctx, pool, evidenceNode, `UPDATE engine_schedules SET revision=revision+1 WHERE node_id=$1 AND engine='ookla' RETURNING valid_since=now()`)
	assertSinceReturns(t, ctx, pool, evidenceNode, `UPDATE engine_schedules SET enabled=false WHERE node_id=$1 AND engine='ookla' RETURNING valid_since=now()`)
	setOoklaSince(t, ctx, pool, &ooklaSinceProven)
	assertNoOoklaSlots(t, ctx, s, "disabled secondary schedule")
}

func assertMirrorGuard(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("mismatched legacy schedule write must fail, got %v", err)
	}
}

func assertLibreSpeedMirror(t *testing.T, ctx context.Context, pool *pgxpool.Pool, interval, offset int) {
	t.Helper()
	var si, so, ei, eo int
	err := pool.QueryRow(ctx, `SELECT s.interval_minutes,s.offset_minutes,e.interval_minutes,e.offset_minutes FROM schedules s
 JOIN engine_schedules e ON e.node_id=s.node_id AND e.engine='librespeed' WHERE s.node_id=$1`, evidenceNode).Scan(&si, &so, &ei, &eo)
	if err != nil || [4]int{si, so, ei, eo} != [4]int{interval, offset, interval, offset} {
		t.Fatalf("mirror %d/%d engine %d/%d (%v), want %d/%d", si, so, ei, eo, err, interval, offset)
	}
}

// A legacy center updates schedules before the Ookla engine row. Rejecting the first statement
// prevents it from committing and reporting success after a LibreSpeed-only replacement.
func TestLegacyScheduleMirrorGuardIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	evidenceFixture(t, ctx, pool)
	mustExec(t, ctx, pool, `UPDATE schedules SET interval_minutes=30,offset_minutes=5,enabled=true WHERE node_id=$1`, evidenceNode)
	mustExec(t, ctx, pool, `INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes) VALUES ($1,'librespeed',15,5)`, evidenceNode)
	mustExec(t, ctx, pool, `DELETE FROM engine_schedules WHERE node_id=$1 AND engine='ookla'`, evidenceNode)
	mustExec(t, ctx, pool, `UPDATE nodes SET installed_engines=ARRAY['ookla','librespeed'],primary_engine='librespeed' WHERE id=$1`, evidenceNode)
	mustExec(t, ctx, pool, `UPDATE schedules s SET interval_minutes=e.interval_minutes,offset_minutes=e.offset_minutes,enabled=e.enabled,
 revision=s.revision+1,updated_at=now() FROM engine_schedules e WHERE e.node_id=s.node_id AND s.node_id=$1 AND e.engine='librespeed'`, evidenceNode)
	assertLibreSpeedMirror(t, ctx, pool, 15, 5)
	_, err := pool.Exec(ctx, `UPDATE schedules SET interval_minutes=60,offset_minutes=0,enabled=true,revision=revision+1,updated_at=now() WHERE node_id=$1`, evidenceNode)
	assertMirrorGuard(t, err)
	assertLibreSpeedMirror(t, ctx, pool, 15, 5)
	mustExec(t, ctx, pool, `UPDATE schedules SET revision=revision+1,updated_at=now() WHERE node_id=$1`, evidenceNode)
	mustExec(t, ctx, pool, `DELETE FROM engine_schedules WHERE node_id=$1`, evidenceNode)
	_, err = pool.Exec(ctx, `UPDATE schedules SET interval_minutes=15,offset_minutes=5,enabled=true WHERE node_id=$1`, evidenceNode)
	assertMirrorGuard(t, err)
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
