package agentapi

import (
	"reflect"
	"testing"

	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

const (
	slotRevision  = "3.7"
	slotMinute    = int64(29400000)
	slotHeartbeat = `{"agent":"1.0","uptime":0,"lastTest":null}`
)

func slotValue() map[string]any {
	return map[string]any{"revision": slotRevision, "minute": slotMinute}
}

func TestResultSlotValid(t *testing.T) {
	parsed, err := ParseResult(change(validResult, "slot", slotValue()))
	if err != nil {
		t.Fatal(err)
	}
	want := &slotevidence.Slot{Revision: slotRevision, Minute: slotMinute}
	if !reflect.DeepEqual(parsed.Slot, want) {
		t.Fatalf("Slot = %+v, want %+v", parsed.Slot, want)
	}
}

func TestResultSlotLegacyOmitted(t *testing.T) {
	parsed, err := ParseResult([]byte(validResult))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Slot != nil {
		t.Fatalf("Slot = %+v, want nil", parsed.Slot)
	}
}

func TestResultSlotRejected(t *testing.T) {
	for name, value := range map[string]any{
		"null":     nil,
		"unknown":  map[string]any{"revision": slotRevision, "minute": slotMinute, "extra": 1},
		"revision": map[string]any{"revision": "3.07", "minute": slotMinute},
		"minute":   map[string]any{"revision": slotRevision, "minute": 0},
		"type":     slotRevision,
	} {
		if _, err := ParseResult(change(validResult, "slot", value)); err == nil {
			t.Fatal("accepted slot", name)
		}
	}
}

func TestResultSlotForbiddenOnManual(t *testing.T) {
	manual := change(validResult, "manual", true)
	if _, err := ParseResult(manual); err != nil {
		t.Fatal("manual without slot:", err)
	}
	if _, err := ParseResult(change(string(manual), "slot", slotValue())); err == nil {
		t.Fatal("accepted valid slot on manual result")
	}
}

func TestHeartbeatSlotEvidence(t *testing.T) {
	parsed, err := ParseHeartbeat(change(slotHeartbeat, "slotEvidence", map[string]any{"revision": slotRevision}))
	if err != nil {
		t.Fatal(err)
	}
	want := &slotevidence.Heartbeat{Revision: slotRevision}
	if !reflect.DeepEqual(parsed.SlotEvidence, want) {
		t.Fatalf("SlotEvidence = %+v, want %+v", parsed.SlotEvidence, want)
	}

	legacy, err := ParseHeartbeat([]byte(slotHeartbeat))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.SlotEvidence != nil {
		t.Fatalf("SlotEvidence = %+v, want nil", legacy.SlotEvidence)
	}

	for name, value := range map[string]any{
		"null":     nil,
		"unknown":  map[string]any{"revision": slotRevision, "extra": 1},
		"revision": map[string]any{"revision": "3.-7"},
		"skip": map[string]any{"revision": slotRevision, "skips": []any{
			map[string]any{"engine": "", "revision": slotRevision, "from": 2, "through": 1},
		}},
	} {
		if _, err := ParseHeartbeat(change(slotHeartbeat, "slotEvidence", value)); err == nil {
			t.Fatal("accepted slotEvidence", name)
		}
	}
}
