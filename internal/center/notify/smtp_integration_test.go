//go:build integration

package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/settings"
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

type simultaneousNotificationPreferences struct {
	Preferences
	arrived chan<- struct{}
	release <-chan struct{}
}

func (p simultaneousNotificationPreferences) NotificationConfig(ctx context.Context, tx pgx.Tx, channel string) (settings.Settings, string, error) {
	p.arrived <- struct{}{}
	select {
	case <-p.release:
		return p.Preferences.NotificationConfig(ctx, tx, channel)
	case <-ctx.Done():
		return settings.Settings{}, "", ctx.Err()
	}
}

func TestRecoverableNotificationSendsOneSMTPMessage(t *testing.T) {
	pool, ctx := database(t)
	tr, finish := smtpRelay(t, "quit")
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	worker := Store{DB: pool, Sender: tr, Settings: simultaneousNotificationPreferences{
		Preferences: smtpPreferences(), arrived: arrived, release: release,
	}}
	const id = "25000000-0000-4000-8000-000000000002"
	errorsByRequest := make(chan error, 2)
	for range 2 {
		go func() {
			d, err := worker.TestWithID(ctx, "email", id)
			if err == nil && (d.ID != id || d.Channel != "email" || d.Status != "pending") {
				err = fmt.Errorf("unexpected queued delivery: id=%s channel=%s status=%s", d.ID, d.Channel, d.Status)
			}
			errorsByRequest <- err
		}()
	}
	// Both requests must see the same missing ID before either INSERT starts.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for range 2 {
		select {
		case <-arrived:
		case <-deadline.C:
			close(release)
			t.Fatal("two requests did not reach configuration before inserting")
		}
	}
	close(release)
	for range 2 {
		if err := <-errorsByRequest; err != nil {
			t.Fatal(err)
		}
	}
	worker.Settings = smtpPreferences()
	if worked, err := worker.Dispatch(ctx); !worked || err != nil {
		t.Fatalf("dispatch worked=%t err=%v", worked, err)
	}
	worker.Settings = preferenceStub{}
	replay, err := worker.TestWithID(ctx, "email", id)
	if err != nil || replay.ID != id || replay.Status != "sent" || replay.Attempts != 1 {
		t.Fatalf("terminal replay = %+v, err=%v", replay, err)
	}
	if conflict, err := worker.TestWithID(ctx, "webhook", id); !errors.Is(err, ErrTestConflict) || conflict.ID != "" {
		t.Fatalf("different channel replay returned ID=%q err=%v", conflict.ID, err)
	}
	if worked, err := worker.Dispatch(ctx); worked || err != nil {
		t.Fatalf("replay rescheduled a delivery: worked=%t err=%v", worked, err)
	}
	checkSMTPReceipt(t, finish())
	checkSMTPQueue(t, &worker, id)
}
