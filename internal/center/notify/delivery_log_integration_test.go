//go:build integration

package notify

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/metrics"
	"github.com/jooservices/speedtest/internal/center/settings"
)

func TestAC2AC3AC4OverdueDeliveryVisibleBeforeExpiry(t *testing.T) {
	pool, ctx := database(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var logs bytes.Buffer
	var view settings.Settings
	view.Notify.Email = settings.ChannelConfig{On: true, To: "marker@example.invalid"}
	worker := Store{DB: pool, Logger: deliveryLogger(&logs), Now: clock, Settings: preferenceStub{view: view, secret: "marker"}, Sender: &Transport{SMTPFrom: "marker@example.invalid", SMTPAddr: "marker"}}
	d, err := worker.Test(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatal("missing attempt", err)
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "channel": "email", "attempt": float64(1), "error": "smtp_endpoint", "status": "pending", "next_attempt_at": "2026-12-17T10:01:00Z"})
	now = now.Add(24*time.Hour + time.Minute)
	checkPendingMetrics(t, &worker)
	checkPendingHistory(t, &worker, d)
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatal("expiry", err)
	}
	if ok, err := worker.Dispatch(ctx); ok || err != nil {
		t.Fatal("terminal row claimed twice", err)
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "channel": "email", "attempt": float64(1), "msg": "notification delivery abandoned", "error": "expired", "status": "failed", "next_attempt_at": nil})
}

func checkPendingMetrics(t *testing.T, worker *Store) {
	t.Helper()
	snapshot, err := (metrics.Collector{DB: worker.DB, Now: worker.Now}).Collect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var metricsText bytes.Buffer
	snapshot.Write(&metricsText)
	if !strings.Contains(metricsText.String(), "speedtest_notification_deliveries_pending 1\n") || !strings.Contains(metricsText.String(), "speedtest_notification_oldest_pending_age_seconds 86460\n") {
		t.Fatal("pending delivery absent from metrics")
	}
}

func checkPendingHistory(t *testing.T, worker *Store, d Delivery) {
	t.Helper()
	items, total, err := worker.Deliveries(t.Context(), DeliveryFilter{Status: "pending"}, 1, 1)
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != d.ID || items[0].Attempts != 1 || items[0].LastAttempt == nil || !items[0].LastAttempt.Equal(d.CreatedAt) {
		t.Fatal("pending delivery absent from history", err)
	}
}

func TestAC2AC3AC4QuietHoldKeepsLastFailure(t *testing.T) {
	pool, ctx := database(t)
	const eventID = "50000000-0000-4000-8000-000000000001"
	const deliveryID = "50000000-0000-4000-8000-000000000002"
	last := time.Date(2026, 12, 17, 15, 3, 17, 0, time.UTC)
	now := last.Add(time.Hour) // 23:03 local, within the default 23:00–07:00 window.
	execute(t, pool, `INSERT INTO alert_events(id,severity,ts,title,event_key,payload)
        VALUES($1,'info',$2,'Daily summary','digest.daily','{"period":"Yesterday","summary":"No speed test results were recorded for this period."}')`, eventID, now.Add(-8*time.Hour))
	execute(t, pool, `INSERT INTO notification_deliveries(id,event_id,channel,attempts,error,created_at,last_attempt,next_attempt_at)
        VALUES($1,$2,'email',13,'notification attempt failed',$3,$4,$5)`, deliveryID, eventID, now.Add(-8*time.Hour), last, now)
	var logs bytes.Buffer
	sender := &recordingSender{}
	view := settings.Settings{CenterURL: "https://fixture.invalid"}
	view.Notify.Email = settings.ChannelConfig{On: true, To: "marker@example.invalid"}
	worker := Store{DB: pool, Logger: deliveryLogger(&logs), Sender: sender, Settings: preferenceStub{view: view}, Now: func() time.Time { return now }}
	for range 2 {
		if ok, err := worker.Dispatch(ctx); !ok || err != nil {
			t.Fatal("quiet check", err)
		}
		d, err := worker.Delivery(ctx, deliveryID)
		if err != nil {
			t.Fatal(err)
		}
		checkHeldHistory(t, d, last)
		now = now.Add(time.Minute)
	}
	if sender.channel != "" || logs.Len() != 0 {
		t.Fatal("quiet checks must not send or log failures")
	}
	now = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	checkReleasedHistory(t, &worker, deliveryID, sender)
}

func checkHeldHistory(t *testing.T, d Delivery, last time.Time) {
	t.Helper()
	if d.Status != "pending" || d.Attempts != 13 || d.LastAttempt == nil || !d.LastAttempt.Equal(last) || d.Error == nil || *d.Error != "notification attempt failed" {
		t.Fatal("quiet hours lost the safe failure or changed the last attempt")
	}
}

func checkReleasedHistory(t *testing.T, worker *Store, id string, sender *recordingSender) {
	t.Helper()
	if ok, err := worker.Dispatch(t.Context()); !ok || err != nil {
		t.Fatal("release", err)
	}
	d, err := worker.Delivery(t.Context(), id)
	if err != nil || sender.channel != "email" || d.Status != "sent" || d.Attempts != 14 || d.Error != nil {
		t.Fatal("successful retry should clear the error", err)
	}
}
