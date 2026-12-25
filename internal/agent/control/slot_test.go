package control

import (
	"context"
	"net/http"
	"testing"

	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

func slotTestEvidence() *slotevidence.Heartbeat {
	return &slotevidence.Heartbeat{Revision: "3.7", Skips: []slotevidence.Skip{{Engine: "ookla", Revision: "3.7", From: 29000000, Through: 29000002}}}
}

func TestSlotEvidenceFailedHeartbeatNeverAcks(t *testing.T) {
	center := &updateCenter{hbStatus: http.StatusInternalServerError}
	c := newUpdateController(t, center)
	acks, confirmed := 0, 0
	c.HeartbeatOK = func() { confirmed++ }
	c.SlotEvidence = func() (*slotevidence.Heartbeat, func()) { return slotTestEvidence(), func() { acks++ } }
	c.heartbeat(context.Background())
	c.heartbeat(context.Background())
	if acks != 0 || confirmed != 0 {
		t.Fatalf("failed heartbeat acked=%d confirmed=%d", acks, confirmed)
	}
	if len(center.heartbeats) == 0 || center.heartbeats[0].SlotEvidence == nil || center.heartbeats[0].SlotEvidence.Revision != "3.7" {
		t.Fatalf("slot evidence was not sent: %+v", center.heartbeats)
	}
}

func TestSlotEvidenceSuccessfulHeartbeatAcksOnceThenConfirms(t *testing.T) {
	center := &updateCenter{}
	c := newUpdateController(t, center)
	var calls []string
	c.HeartbeatOK = func() { calls = append(calls, "confirm") }
	c.SlotEvidence = func() (*slotevidence.Heartbeat, func()) {
		return slotTestEvidence(), func() { calls = append(calls, "ack") }
	}
	c.heartbeat(context.Background())
	if len(calls) != 2 || calls[0] != "ack" || calls[1] != "confirm" {
		t.Fatalf("calls = %v, want [ack confirm]", calls)
	}
	if len(center.heartbeats) != 1 {
		t.Fatalf("heartbeats = %d", len(center.heartbeats))
	}
	got := center.heartbeats[0].SlotEvidence
	want := slotTestEvidence()
	if got == nil || got.Revision != want.Revision || len(got.Skips) != 1 || got.Skips[0] != want.Skips[0] {
		t.Fatalf("slot evidence = %+v", got)
	}
}

func TestSlotEvidenceAbsentLeavesHeartbeatUnchanged(t *testing.T) {
	for name, fn := range map[string]func() (*slotevidence.Heartbeat, func()){
		"nil hook":  nil,
		"opted out": func() (*slotevidence.Heartbeat, func()) { return nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			center := &updateCenter{}
			c := newUpdateController(t, center)
			confirmed := 0
			c.HeartbeatOK = func() { confirmed++ }
			c.SlotEvidence = fn
			c.heartbeat(context.Background())
			if confirmed != 1 || len(center.heartbeats) != 1 || center.heartbeats[0].SlotEvidence != nil {
				t.Fatalf("confirmed=%d heartbeats=%+v", confirmed, center.heartbeats)
			}
		})
	}
}
