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
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != d.ID || items[0].Attempts != 1 || items[0].LastAttempt == nil || !items[0].LastAttempt.Equal(d.CreatedAt) || items[0].NextAttemptAt == nil || items[0].NextAttemptAt.After(d.CreatedAt.Add(24*time.Hour)) || items[0].HoldReason != nil {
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
	const initialEventID = "50000000-0000-4000-8000-000000000003"
	const initialID = "50000000-0000-4000-8000-000000000004"
	initialDeadline := now.Add(3 * time.Minute)
	execute(t, pool, `INSERT INTO alert_events(id,severity,ts,title,event_key,payload)
        VALUES($1,'info',$2,'Daily summary','digest.daily','{"period":"Yesterday","summary":"No speed test results were recorded for this period."}')`, initialEventID, now.Add(-8*time.Hour))
	execute(t, pool, `INSERT INTO notification_deliveries(id,event_id,channel,status,attempts,created_at,next_attempt_at)
        VALUES($1,$2,'email','pending',0,$3,$4)`, initialID, initialEventID, initialDeadline.Add(-24*time.Hour), now)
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
		finishQuietCheck(t, &worker, deliveryID, initialID, last, now)
		now = now.Add(time.Minute)
	}
	if sender.channel != "" || logs.Len() != 0 {
		t.Fatal("quiet checks must not send or log failures")
	}
	now = initialDeadline
	checkExpiredInitial(t, &worker, deliveryID, initialID, last, now)
	now = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	checkReleasedHistory(t, &worker, deliveryID, sender)
	checkReleasedHold(t, &worker, deliveryID, now)
}

func dispatchRemaining(t *testing.T, worker *Store, due int) {
	t.Helper()
	for range due {
		if ok, err := worker.Dispatch(t.Context()); !ok || err != nil {
			t.Fatal("quiet check", err)
		}
	}
	if ok, err := worker.Dispatch(t.Context()); ok || err != nil {
		t.Fatal("held delivery claimed before its next check", err)
	}
}

func finishQuietCheck(t *testing.T, worker *Store, retryID, initialID string, last, now time.Time) {
	t.Helper()
	dispatchRemaining(t, worker, 1)
	next := now.Add(time.Minute)
	retry := checkHold(t, worker, retryID, next)
	checkHeldHistory(t, retry, last)
	initial := checkHold(t, worker, initialID, next)
	if initial.Status != "pending" || initial.Attempts != 0 || initial.LastAttempt != nil || initial.Error != nil {
		t.Fatal("initial quiet hold must not count an attempt or invent a failure")
	}
	checkHeldList(t, worker, retry, initial)
}

func checkHold(t *testing.T, worker *Store, id string, next time.Time) Delivery {
	t.Helper()
	d, err := worker.Delivery(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if d.HoldReason == nil || *d.HoldReason != "quiet_hours" || d.NextAttemptAt == nil || !d.NextAttemptAt.Equal(next) {
		t.Fatal("held delivery must report quiet_hours and the next check one minute later")
	}
	return d
}

func checkHeldList(t *testing.T, worker *Store, want ...Delivery) {
	t.Helper()
	items, total, err := worker.Deliveries(t.Context(), DeliveryFilter{Status: "pending"}, 1, len(want))
	if err != nil || total != len(want) || len(items) != len(want) {
		t.Fatal("held deliveries absent from history", err)
	}
	byID := map[string]Delivery{}
	for _, d := range want {
		byID[d.ID] = d
	}
	for _, item := range items {
		d, ok := byID[item.ID]
		if !ok || !sameHold(item, d) {
			t.Fatal("history list and detail disagree on hold metadata")
		}
	}
}

func sameHold(a, b Delivery) bool {
	return a.HoldReason != nil && b.HoldReason != nil && *a.HoldReason == *b.HoldReason &&
		a.NextAttemptAt != nil && b.NextAttemptAt != nil && a.NextAttemptAt.Equal(*b.NextAttemptAt) &&
		a.Attempts == b.Attempts && a.Status == b.Status
}

func holdCleared(d Delivery) bool {
	return d.HoldReason == nil && d.NextAttemptAt == nil
}

func checkExpiredInitial(t *testing.T, worker *Store, retryID, initialID string, last, now time.Time) {
	t.Helper()
	dispatchRemaining(t, worker, 2)
	d, err := worker.Delivery(t.Context(), initialID)
	if err != nil || d.Status != "failed" || d.Attempts != 0 || d.LastAttempt != nil || d.Error == nil || *d.Error != "delivery expired after 24 hours" || !holdCleared(d) {
		t.Fatal("terminal result must clear hold metadata", err)
	}
	checkHeldHistory(t, checkHold(t, worker, retryID, now.Add(time.Minute)), last)
}

func checkReleasedHold(t *testing.T, worker *Store, id string, now time.Time) {
	t.Helper()
	d, err := worker.Delivery(t.Context(), id)
	if err != nil || d.Status != "sent" || d.Attempts != 14 || d.LastAttempt == nil || !d.LastAttempt.Equal(now) || !holdCleared(d) {
		t.Fatal("release after quiet hours must send once and clear hold metadata", err)
	}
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
