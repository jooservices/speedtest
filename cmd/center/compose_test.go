package main

import (
	"log/slog"
	"testing"

	"github.com/jooservices/speedtest/internal/center/notify"
	"github.com/jooservices/speedtest/internal/center/telemetry"
	"github.com/jooservices/speedtest/internal/shared/config"
)

func TestNewOperationalStoresWiresChannelReadiness(t *testing.T) {
	logger := slog.Default()

	t.Run("without notification settings", func(t *testing.T) {
		_, alertStore, retention := newOperationalStores(nil, config.CenterConfig{}, logger, nil, telemetry.New("test"))
		if alertStore.ChannelReadiness != nil {
			t.Fatal("channel readiness is set without a notification store")
		}
		alertStore.ObserveRun(true)
		retention.ObserveRun(true)
	})

	t.Run("with notification settings", func(t *testing.T) {
		notifications := &notify.Store{}
		_, alertStore, retention := newOperationalStores(nil, config.CenterConfig{}, logger, notifications, telemetry.New("test"))
		if alertStore.ChannelReadiness != notifications {
			t.Fatal("alert store does not use the notification store for channel readiness")
		}
		if notifications.ObserveRun == nil {
			t.Fatal("notification worker metrics callback is not configured")
		}
		notifications.ObserveRun(true)
		alertStore.ObserveRun(true)
		retention.ObserveRun(true)
	})
}
