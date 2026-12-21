package notify

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/catalog"
	"github.com/jooservices/speedtest/internal/center/settings"
)

type digestPreferencesFixture struct {
	view   settings.Settings
	secret string
	err    error
}

func (p digestPreferencesFixture) NotificationConfig(context.Context, pgx.Tx, string) (settings.Settings, string, error) {
	return p.view, p.secret, p.err
}

func TestAC2DigestPublisherRejectsNonDigestEvent(t *testing.T) {
	if err := (&Store{}).PublishDigestEventTx(t.Context(), nil, "test.success", nil); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("PublishDigestEventTx() error = %v, want ErrInvalidEvent", err)
	}
}

func TestAC2DigestChannelSelectionUsesOnlyEnabledConfiguredDestinations(t *testing.T) {
	view := settings.Settings{}
	view.Notify.Email = settings.ChannelConfig{On: true, To: "owner@example.test"}
	view.Notify.Telegram = settings.ChannelConfig{On: true, To: "10001"}
	configured := digestPreferencesFixture{view: view, secret: "configured"}
	disabledView := view
	disabledView.Notify.Email.On = false
	readFailure := errors.New("settings read failed")
	for _, test := range []struct {
		name        string
		preferences digestPreferencesFixture
		channels    []string
		allowed     []string
		want        []string
		wantErr     error
	}{
		{name: "filters supported channels", preferences: configured, channels: []string{"telegram", "email", "slack"}, allowed: []string{"telegram", "email"}, want: []string{"telegram", "email"}},
		{name: "skips disabled destination", preferences: digestPreferencesFixture{view: disabledView, secret: "configured"}, channels: []string{"email", "telegram"}, allowed: []string{"telegram", "email"}, want: []string{"telegram"}},
		{name: "propagates settings failure", preferences: digestPreferencesFixture{err: readFailure}, channels: []string{"email"}, allowed: []string{"email"}, wantErr: readFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &Store{Settings: test.preferences}
			got, err := configuredChannels(t.Context(), store, nil, test.channels, test.allowed)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("configuredChannels() error = %v, want %v", err, test.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(got, test.want) {
				t.Fatalf("configuredChannels() = %v, %v; want %v", got, err, test.want)
			}
		})
	}
}

func TestConfiguredChannelsUsesCurrentChannelReadiness(t *testing.T) {
	view := settings.Settings{}
	view.Notify.Email = settings.ChannelConfig{On: true, To: "owner@example.test"}
	view.Notify.Telegram = settings.ChannelConfig{On: true, To: "10001"}
	store := &Store{Settings: digestPreferencesFixture{view: view}}

	got, err := store.ConfiguredChannels(t.Context(), nil, []string{"email", "telegram"})
	if err != nil || !slices.Equal(got, []string{"email"}) {
		t.Fatalf("ConfiguredChannels() = %v, %v; want [email]", got, err)
	}
}

func TestMergeAndValidateEventWrite(t *testing.T) {
	base, ok := catalog.LookupEvent("test.success")
	if !ok {
		t.Fatal("missing catalog event")
	}
	view := mergeEvent(base, eventOverride{})
	if view.Customized || !view.Enabled || view.Key != "test.success" || !view.NodeScoped || view.ISPScope == nil {
		t.Fatalf("defaults: %+v", view)
	}
	view = mergeEvent(base, eventOverride{Present: true, Enabled: false, Severity: "warn", Channels: []string{"email"}})
	if !view.Customized || view.Enabled || view.Severity != "warn" || len(view.Channels) != 1 {
		t.Fatalf("override: %+v", view)
	}
	if err := validateEventWrite("crit", []string{"telegram", "email"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sev string
		ch  []string
	}{
		{"bad", []string{"telegram"}},
		{"info", nil},
		{"info", []string{}},
		{"info", []string{"telegram", "telegram"}},
		{"info", []string{"nope"}},
		{"info", []string{"email", "telegram", "slack", "webhook", "email"}},
	} {
		if err := validateEventWrite(tc.sev, tc.ch); err != ErrInvalidEvent {
			t.Fatalf("%v %v: %v", tc.sev, tc.ch, err)
		}
	}
}

func TestQualityThresholdsIncludeIntegerConsecutiveCount(t *testing.T) {
	base, _ := catalog.LookupEvent("quality.ping_high")
	for _, value := range []float64{1, 2, 100} {
		if err := validateRuntimePatch(base, EventPatch{Thresholds: map[string]float64{"for_tests": value}}); err != nil {
			t.Errorf("valid consecutive count %v rejected: %v", value, err)
		}
	}
	for _, value := range []float64{0, 1.5, 101} {
		if err := validateRuntimePatch(base, EventPatch{Thresholds: map[string]float64{"for_tests": value}}); err == nil {
			t.Errorf("invalid consecutive count %v accepted", value)
		}
	}
	if err := validateRuntimePatch(base, EventPatch{Thresholds: map[string]float64{"unknown": 1}}); err == nil {
		t.Fatal("unknown quality threshold accepted")
	}
	loginBurst, _ := catalog.LookupEvent("security.login_burst")
	for _, value := range []float64{1, 5, 100} {
		if err := validateRuntimePatch(loginBurst, EventPatch{Thresholds: map[string]float64{"attempts": value}}); err != nil {
			t.Errorf("valid attempt threshold %v rejected: %v", value, err)
		}
	}
	for _, value := range []float64{0, 5.5, 101} {
		if err := validateRuntimePatch(loginBurst, EventPatch{Thresholds: map[string]float64{"attempts": value}}); err == nil {
			t.Errorf("invalid attempt threshold %v accepted", value)
		}
	}
}

func TestDeliveryWindowInvalidPolicyDoesNotChangeSettings(t *testing.T) {
	for name, patch := range map[string]EventPatch{
		"negative cooldown":      {CooldownSeconds: new(-1)},
		"repeat beyond one week": {RepeatSeconds: new(604801)},
		"partial window":         {MaintenanceStart: new("09:00")},
		"missing end":            {MaintenanceStart: new("09:00"), MaintenanceEnd: new(" ")},
		"invalid start":          {MaintenanceStart: new("24:00"), MaintenanceEnd: new("10:00")},
		"invalid end":            {MaintenanceStart: new("09:00"), MaintenanceEnd: new("10:60")},
		"unknown timezone":       {MaintenanceTimezone: new("Invalid/Unknown")},
		"blank ISP":              {ISPScope: []string{" "}},
		"repeated ISP":           {ISPScope: []string{" Fiber", "fiber "}},
		"long ISP":               {ISPScope: []string{strings.Repeat("x", 121)}},
		"too many ISPs":          {ISPScope: make([]string, 101)},
	} {
		t.Run(name, func(t *testing.T) {
			db := newMemEventDB()
			_, err := (&EventStore{DB: db}).UpdateEvent(t.Context(), "test.success", patch)
			if !errors.Is(err, ErrInvalidEvent) || len(db.settings) != 0 {
				t.Fatalf("err=%v persisted overrides=%d", err, len(db.settings))
			}
		})
	}
}

func TestDeliveryWindowAppliesOwnerTimezoneAndScope(t *testing.T) {
	store := &EventStore{DB: newMemEventDB()}
	view, err := store.UpdateEvent(t.Context(), "test.success", EventPatch{
		MaintenanceStart: new(" 09:00 "), MaintenanceEnd: new("10:00"), MaintenanceTimezone: new(" Asia/Ho_Chi_Minh "),
		ISPScope: []string{" Fiber "},
	})
	if err != nil || !slices.Equal(view.ISPScope, []string{"Fiber"}) {
		t.Fatalf("scope=%v err=%v", view.ISPScope, err)
	}
	start := time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, level, isp string
		offset           time.Duration
		want             bool
	}{
		{"before start", "info", "fiber", -time.Second, true},
		{"start inclusive", "info", "Fiber", 0, false},
		{"end exclusive", "info", "FIBER ", time.Hour, true},
		{"critical bypasses quiet hours", "crit", "fiber", 0, true},
		{"critical respects scope", "crit", "other", 0, false},
	} {
		if got := eventWindowAllows(view, tc.level, map[string]string{"isp": tc.isp}, start.Add(tc.offset)); got != tc.want {
			t.Errorf("%s allowed=%t", tc.name, got)
		}
	}
	view, err = store.UpdateEvent(t.Context(), "test.success", EventPatch{MaintenanceStart: new(""), MaintenanceEnd: new(""), MaintenanceTimezone: new(" "), ISPScope: []string{}})
	if err != nil || view.MaintenanceTimezone != "UTC" || !eventWindowAllows(view, "info", nil, start) {
		t.Errorf("clearing maintenance and scope failed, timezone=%q err=%v", view.MaintenanceTimezone, err)
	}
}

func TestDeliveryPolicyHonorsLongerIntervalBeforeRequeue(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cooldown, repeat int
		elapsed          time.Duration
		want             bool
	}{
		{"repeat still active", 30, 60, 59 * time.Second, false},
		{"cooldown still active", 60, 30, 59 * time.Second, false},
		{"repeat elapsed", 30, 60, time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx := publicationFixture()
			_, err := (&EventStore{DB: tx.db}).UpdateEvent(t.Context(), "test.success", EventPatch{CooldownSeconds: &tc.cooldown, RepeatSeconds: &tc.repeat})
			if err != nil {
				t.Fatal(err)
			}
			tx.last = new(store.now().Add(-tc.elapsed))
			err = store.PublishEventTx(t.Context(), tx, "test.success", "node-id", nil)
			if err != nil || len(tx.events) != 1 {
				t.Fatalf("events=%d err=%v", len(tx.events), err)
			}
			if queued := len(tx.events[0].channels) > 0; queued != tc.want {
				t.Errorf("queued=%t, want %t", queued, tc.want)
			}
		})
	}
}

func TestDeliveryFilteredByOwnerSelectionAndNodeOverride(t *testing.T) {
	for _, tc := range []struct {
		name          string
		enabled       bool
		allowed, want []string
	}{
		{"only email allowed", true, []string{"email"}, []string{"email"}},
		{"no allowed destinations", true, []string{}, nil},
		{"node disabled", false, []string{"email", "telegram"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx := publicationFixture()
			tx.db.settings["test.success"] = eventOverride{Present: true, Enabled: true, Severity: "info", Channels: []string{"telegram", "email"}}
			tx.db.nodes["test.success|node-id"] = tc.enabled
			send, err := store.publishEventTxWithChannelFilter(t.Context(), tx, "test.success", "node-id", nil, store.now(), "", tc.allowed)
			if err != nil || len(tx.events) != 1 {
				t.Fatalf("events=%d err=%v", len(tx.events), err)
			}
			got := tx.events[0]
			if send != (len(tc.want) > 0) || !slices.Equal(got.channels, tc.want) || got.data["node"] != "Router" {
				t.Errorf("send=%t channels=%v node=%q", send, got.channels, got.data["node"])
			}
		})
	}
}

func TestDeliveryEscalationDoesNotLoopOrRetryFailedChannel(t *testing.T) {
	for _, tc := range []struct {
		name, source          string
		already, unconfigured bool
		want                  int
	}{
		{"alternate channel", "test.success", false, false, 1},
		{"previously escalated", "test.success", true, false, 0},
		{"recursive failure", "platform.delivery_failing", false, false, 0},
		{"no other destination", "test.success", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tx := publicationFixture()
			tx.source = tc.source
			if tc.already {
				tx.escalated = new(store.now())
			}
			if tc.unconfigured {
				store.Settings = digestPreferencesFixture{}
			}
			err := store.escalateDeliveryFailure(t.Context(), tx, "delivery", "source", "telegram", 3, store.now(), "service_unavailable")
			if err != nil || len(tx.events) != tc.want {
				t.Fatalf("events=%d err=%v", len(tx.events), err)
			}
			if (tx.escalated != nil) != (tc.already || tc.want > 0) {
				t.Error("wrong escalation marker")
			}
			if tc.want > 0 {
				checkEscalation(t, tx.events[0])
			}
		})
	}
}

func checkEscalation(t *testing.T, event publishedEvent) {
	t.Helper()
	if event.key != "platform.delivery_failing" || !slices.Equal(event.channels, []string{"email"}) {
		t.Errorf("key=%s channels=%v", event.key, event.channels)
	}
	if event.data["channel"] != "telegram" || event.data["count"] != "3" || event.data["failure_reason"] != "service_unavailable" {
		t.Error("missing failure diagnostics")
	}
}

func TestDeliveryEscalationFailureDoesNotMarkAsSent(t *testing.T) {
	for _, stage := range []string{"settings", "outbox"} {
		t.Run(stage, func(t *testing.T) {
			store, tx := publicationFixture()
			tx.source = "test.success"
			if stage == "settings" {
				store.Settings = digestPreferencesFixture{err: errPublicationWrite}
			} else {
				tx.failWrite = "alert_notification_outbox"
			}
			err := store.escalateDeliveryFailure(t.Context(), tx, "delivery", "source", "telegram", 3, store.now(), "service_unavailable")
			if !errors.Is(err, errPublicationWrite) || tx.escalated != nil {
				t.Errorf("failed escalation must remain retryable, err=%v", err)
			}
		})
	}
}
