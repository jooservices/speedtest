//go:build integration

package notify

import (
	"bytes"
	"log/slog"
	"testing"
	"time"
)

func TestAC3SMTPDispatchAfterAcknowledgement(t *testing.T) {
	pool, ctx := database(t)
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	tr, finish := smtpRelay(t, "quit")
	var logs bytes.Buffer
	worker := Store{DB: pool, Settings: smtpPreferences(), Sender: tr, Now: func() time.Time { return now }, Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	queued, err := worker.Test(ctx, "email")
	if err != nil {
		t.Fatal(err)
	}

	// Poll again at the former retry time even if the first transition regresses.
	for poll := 1; poll <= 2; poll++ {
		worked, err := worker.Dispatch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		current, err := worker.Delivery(ctx, queued.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("poll=%d worked=%t status=%s attempts=%d", poll, worked, current.Status, current.Attempts)
		if worked != (poll == 1) || current.Status != "sent" || current.Attempts != 1 || current.Error != nil {
			t.Error("unexpected SMTP delivery transition")
		}
		now = now.Add(time.Minute)
	}

	checkSMTPReceipt(t, finish())
	checkSMTPQueue(t, &worker, queued.ID)
	if logs.Len() != 0 {
		t.Error("successful SMTP dispatch produced unexpected log output")
	}
}

func checkSMTPReceipt(t *testing.T, relay smtpReceipts) {
	t.Helper()
	t.Logf("sessions=%d accepted=%d quit_rejected=%d", relay.sessions, relay.accepted, relay.rejectedQuit)
	if relay.sessions != 1 || relay.accepted != 1 || relay.rejectedQuit != 1 {
		t.Error("expected one accepted message followed by one rejected QUIT")
	}
}

func checkSMTPQueue(t *testing.T, worker *Store, id string) {
	t.Helper()
	rows, total, err := worker.Deliveries(t.Context(), DeliveryFilter{}, 1, 2)
	if err != nil || total != 1 || len(rows) != 1 || rows[0].ID != id {
		t.Error("expected exactly one delivery")
	}
}
