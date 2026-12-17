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
	snapshot, err := (metrics.Collector{DB: pool, Now: clock}).Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var metricsText bytes.Buffer
	snapshot.Write(&metricsText)
	if !strings.Contains(metricsText.String(), "speedtest_notification_deliveries_pending 1\n") || !strings.Contains(metricsText.String(), "speedtest_notification_oldest_pending_age_seconds 86460\n") {
		t.Fatal("pending delivery absent from metrics")
	}
	items, total, err := worker.Deliveries(ctx, DeliveryFilter{Status: "pending"}, 1, 1)
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != d.ID || items[0].Attempts != 1 || items[0].LastAttempt == nil || !items[0].LastAttempt.Equal(d.CreatedAt) {
		t.Fatal("pending delivery absent from history", err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatal("expiry", err)
	}
	if ok, err := worker.Dispatch(ctx); ok || err != nil {
		t.Fatal("terminal row claimed twice", err)
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "channel": "email", "attempt": float64(1), "msg": "notification delivery abandoned", "error": "expired", "status": "failed", "next_attempt_at": nil})
}
