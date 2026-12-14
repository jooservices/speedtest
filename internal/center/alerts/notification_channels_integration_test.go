//go:build integration

package alerts_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/notify"
)

var alertChannelTestTime = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func TestAlertRulesSkipUnconfiguredChannelsIntegration(t *testing.T) {
	t.Run("keeps configured channel and removes unconfigured channel", func(t *testing.T) {
		pool, ctx := integrationDB(t)
		store, worker, ruleID := offlineRuleFixture(t, pool, []string{"email"}, []string{"email", "telegram"})
		if err := store.EvaluateOffline(ctx); err != nil {
			t.Fatal("evaluate alert rule:", err)
		}

		var channels []string
		if err := pool.QueryRow(ctx, `SELECT o.channels FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id WHERE e.rule_id=$1`, ruleID).Scan(&channels); err != nil {
			t.Fatal("read alert outbox channels:", err)
		}
		if !slices.Equal(channels, []string{"email"}) {
			t.Fatalf("outbox channels = %v, want [email]", channels)
		}
		if consumed, err := worker.Consume(ctx); err != nil || !consumed {
			t.Fatalf("consume alert outbox = %t, %v", consumed, err)
		}
		assertDeliveryCount(t, ctx, pool, ruleID, "email", 1)
		assertDeliveryCount(t, ctx, pool, ruleID, "telegram", 0)
	})

	t.Run("creates no outbox or delivery when every channel is unconfigured", func(t *testing.T) {
		pool, ctx := integrationDB(t)
		store, worker, ruleID := offlineRuleFixture(t, pool, []string{"email"}, []string{"telegram"})
		if err := store.EvaluateOffline(ctx); err != nil {
			t.Fatal("evaluate alert rule:", err)
		}

		if got := scalar(t, ctx, pool, `SELECT count(*) FROM alert_notification_outbox WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1)`, ruleID); got != 0 {
			t.Fatalf("outbox rows = %d, want 0", got)
		}
		if consumed, err := worker.Consume(ctx); err != nil || consumed {
			t.Fatalf("consume empty alert outbox = %t, %v", consumed, err)
		}
		assertDeliveryCount(t, ctx, pool, ruleID, "telegram", 0)
	})
}

func TestConfiguredAlertRuleChannelStillDeliversIntegration(t *testing.T) {
	pool, ctx := integrationDB(t)
	calls := 0
	sender := integrationNotificationSender(func(_ context.Context, channel, to, secret, message string) error {
		if channel != "email" || to != "owner@example.test" || secret != "" || message == "" {
			t.Fatalf("unexpected configured-channel send: channel=%q to=%q secret-present=%t message-present=%t", channel, to, secret != "", message != "")
		}
		calls++
		return nil
	})
	store, worker, ruleID := offlineRuleFixtureWithSender(t, pool, []string{"email"}, []string{"email"}, sender)
	if err := store.EvaluateOffline(ctx); err != nil {
		t.Fatal("evaluate alert rule:", err)
	}
	if consumed, err := worker.Consume(ctx); err != nil || !consumed {
		t.Fatalf("consume alert outbox = %t, %v", consumed, err)
	}
	if dispatched, err := worker.Dispatch(ctx); err != nil || !dispatched {
		t.Fatalf("dispatch configured email = %t, %v", dispatched, err)
	}
	if calls != 1 {
		t.Fatalf("email send calls = %d, want 1", calls)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM notification_deliveries WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1) AND channel='email'`, ruleID).Scan(&status); err != nil {
		t.Fatal("read configured email delivery:", err)
	}
	if status != "sent" {
		t.Fatalf("configured email status = %q, want sent", status)
	}
}

func offlineRuleFixture(t *testing.T, pool *pgxpool.Pool, configured, selected []string) (*alerts.Store, *notify.Store, string) {
	return offlineRuleFixtureWithSender(t, pool, configured, selected, nil)
}

func offlineRuleFixtureWithSender(t *testing.T, pool *pgxpool.Pool, configured, selected []string, sender notify.Sender) (*alerts.Store, *notify.Store, string) {
	t.Helper()
	store, worker := integrationAlertStores(t, pool, configured, sender)
	store.Now = func() time.Time { return alertChannelTestTime }
	worker.Now = func() time.Time { return alertChannelTestTime }
	if _, err := pool.Exec(t.Context(), `UPDATE alert_rules SET enabled=false WHERE metric='offline' AND node_ids IS NULL AND engine IS NULL`); err != nil {
		t.Fatal("disable default offline rule:", err)
	}
	created := alertChannelTestTime.Add(-4 * time.Hour)
	addNode(t, t.Context(), pool, testNodeID, "notification-channel-node", created, 30)
	if _, err := pool.Exec(t.Context(), `UPDATE nodes SET last_seen_at=$2 WHERE id=$1`, testNodeID, alertChannelTestTime.Add(-2*time.Hour)); err != nil {
		t.Fatal("set offline fixture heartbeat:", err)
	}
	if _, err := (&notify.EventStore{DB: pool}).UpdateEvent(t.Context(), "node.offline", notify.EventPatch{Channels: selected}); err != nil {
		t.Fatal("configure offline alert channels:", err)
	}
	ruleID := addRule(t, t.Context(), store, "offline-channel-rule", alerts.RuleInput{
		Name: "Offline notification channels", Metric: "offline", Op: "=", Value: 1, ForTests: 1,
		AllNodes: true, Severity: "crit", Channels: selected, Enabled: true,
	})
	return store, worker, ruleID
}

func assertDeliveryCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ruleID, channel string, want int) {
	t.Helper()
	got := scalar(t, ctx, pool, `SELECT count(*) FROM notification_deliveries WHERE event_id IN (SELECT id FROM alert_events WHERE rule_id=$1) AND channel=$2`, ruleID, channel)
	if got != want {
		t.Fatalf("%s delivery rows = %d, want %d", channel, got, want)
	}
}
