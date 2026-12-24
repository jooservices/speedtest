package notify

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/center/catalog"
)

var overduePlaceholderPattern = regexp.MustCompile(`\{([a-z_]+)\}`)

func overdueLookup(t *testing.T, key string) catalog.Event {
	t.Helper()
	event, ok := catalog.LookupEvent(key)
	if !ok {
		t.Fatalf("%s missing from catalog", key)
	}
	return event
}

func TestOverdueCatalogLookupAndDefaults(t *testing.T) {
	checkOverdueDefaults(t, overdueLookup(t, "test.overdue"))
	checkOnScheduleDefaults(t, overdueLookup(t, "test.on_schedule"))
	checkOverdueEventOrder(t)
}

func checkOverdueDefaults(t *testing.T, overdue catalog.Event) {
	t.Helper()
	if overdue.Category != "tests" || overdue.Severity != "warn" || overdue.Enabled {
		t.Fatalf("overdue defaults: category=%q severity=%q enabled=%v", overdue.Category, overdue.Severity, overdue.Enabled)
	}
	if overdue.AlertMetric != "" {
		t.Fatalf("overdue alert metric = %q, want none", overdue.AlertMetric)
	}
	if len(overdue.Thresholds) != 1 || overdue.Thresholds[catalog.OverdueGraceKey] != catalog.OverdueGraceDefault || catalog.OverdueGraceDefault != 10 {
		t.Fatalf("overdue thresholds = %v", overdue.Thresholds)
	}
}

func checkOnScheduleDefaults(t *testing.T, recovery catalog.Event) {
	t.Helper()
	if recovery.Category != "tests" || recovery.Severity != "info" || !recovery.Enabled {
		t.Fatalf("on_schedule defaults: category=%q severity=%q enabled=%v", recovery.Category, recovery.Severity, recovery.Enabled)
	}
	if recovery.AlertMetric != "" || len(recovery.Thresholds) != 0 || recovery.RecoveryKey != "" {
		t.Fatalf("on_schedule must be a plain recovery: %+v", recovery)
	}
}

func checkOverdueEventOrder(t *testing.T) {
	t.Helper()
	keys := []string{}
	for _, e := range catalog.Events() {
		keys = append(keys, e.Key)
	}
	at := slices.Index(keys, "test.recovered")
	if at < 0 || at+2 >= len(keys) || keys[at+1] != "test.overdue" || keys[at+2] != "test.on_schedule" {
		t.Fatalf("overdue events must follow test.recovered: %v", keys)
	}
}

func TestOverdueTemplatesUseKnownPlaceholders(t *testing.T) {
	for _, key := range []string{"test.overdue", "test.on_schedule"} {
		event := overdueLookup(t, key)
		for _, name := range []string{"kind", "due", "grace_minutes", "engine"} {
			if !catalog.ValidEventPlaceholder(key, name) {
				t.Errorf("%s: placeholder %q not allowed", key, name)
			}
		}
		for _, channel := range []string{"email", "telegram", "slack", "webhook"} {
			checkOverdueChannelTemplate(t, key, channel, event)
		}
	}
	if !strings.Contains(overdueLookup(t, "test.overdue").Templates["email"], "{grace_minutes}") {
		t.Error("overdue template must mention grace_minutes")
	}
}

func checkOverdueChannelTemplate(t *testing.T, key, channel string, event catalog.Event) {
	t.Helper()
	body, ok := event.Templates[channel]
	if !ok {
		t.Fatalf("%s: missing %s template", key, channel)
	}
	if !strings.Contains(body, "{engine}") || !strings.Contains(body, "{due}") {
		t.Errorf("%s/%s must expose engine and due: %q", key, channel, body)
	}
	for _, match := range overduePlaceholderPattern.FindAllStringSubmatch(body, -1) {
		if !catalog.ValidEventPlaceholder(key, match[1]) {
			t.Errorf("%s/%s uses unknown placeholder %q", key, channel, match[1])
		}
	}
}

func TestOverdueGraceMinutesBounds(t *testing.T) {
	if catalog.OverdueGraceMin != 1 || catalog.OverdueGraceMax != 1440 {
		t.Fatalf("grace range = %d..%d", catalog.OverdueGraceMin, catalog.OverdueGraceMax)
	}
	overdue := overdueLookup(t, "test.overdue")
	cases := []struct {
		value float64
		ok    bool
	}{
		{1, true}, {10, true}, {1440, true},
		{0, false}, {-1, false}, {1441, false},
		{0.5, false}, {10.5, false}, {1439.9, false},
		{math.NaN(), false}, {math.Inf(1), false}, {math.Inf(-1), false},
	}
	for _, tc := range cases {
		err := validateRuntimeThresholds(overdue, map[string]float64{catalog.OverdueGraceKey: tc.value})
		if (err == nil) != tc.ok {
			t.Errorf("grace_minutes=%v: err=%v, want ok=%v", tc.value, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("grace_minutes=%v: err=%v, want ErrInvalidEvent", tc.value, err)
		}
	}
	if err := validateRuntimeThresholds(overdue, map[string]float64{"for_tests": 2}); !errors.Is(err, ErrInvalidEvent) {
		t.Errorf("overdue accepted foreign threshold: %v", err)
	}
	for _, key := range []string{"test.on_schedule", "test.failed"} {
		if err := validateRuntimeThresholds(overdueLookup(t, key), map[string]float64{catalog.OverdueGraceKey: 10}); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s accepted grace_minutes: %v", key, err)
		}
	}
}

func TestOverdueRoutingScopeAndRecovery(t *testing.T) {
	overdue := overdueLookup(t, "test.overdue")
	recovery := overdueLookup(t, "test.on_schedule")
	checkOverdueScopes(t, overdue, recovery)
	if overdue.RecoveryKey != recovery.Key {
		t.Fatalf("overdue recovery key = %q", overdue.RecoveryKey)
	}
	if openers := countRecoveryOpeners(recovery.Key); openers != 1 {
		t.Fatalf("test.on_schedule must recover only test.overdue, got %d openers", openers)
	}
	if _, ok := catalog.EventForAlertMetric(""); ok {
		if e, _ := catalog.EventForAlertMetric(""); e.Key == overdue.Key || e.Key == recovery.Key {
			t.Fatalf("%s must not map to a legacy alert metric", e.Key)
		}
	}
}

func checkOverdueScopes(t *testing.T, events ...catalog.Event) {
	t.Helper()
	for _, event := range events {
		if !event.NodeScoped || event.EngineScoped {
			t.Errorf("%s scope: node=%v engine=%v", event.Key, event.NodeScoped, event.EngineScoped)
		}
		if len(event.Channels) == 0 {
			t.Errorf("%s has no default channels", event.Key)
		}
	}
}

func countRecoveryOpeners(recoveryKey string) int {
	openers := 0
	for _, e := range catalog.Events() {
		if e.RecoveryKey == recoveryKey {
			openers++
		}
	}
	return openers
}
