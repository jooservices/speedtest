package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jooservices/speedtest/internal/center/settings"
)

type deliveryTx struct {
	pgx.Tx
	commitErr error
	execErr   error
	queryErr  error
}

func (tx deliveryTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if tx.queryErr != nil {
		return nil, tx.queryErr
	}
	return &memRows{}, nil
}

func (deliveryTx) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(query, "SELECT detail="):
		return memRow{vals: []any{false}}
	case strings.Contains(query, "SELECT severity FROM"):
		return memRow{vals: []any{"warn"}}
	default:
		return memRow{err: errors.New("marker")}
	}
}

func (tx deliveryTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("UPDATE 1"), tx.execErr
}

func (tx deliveryTx) Commit(context.Context) error { return tx.commitErr }

func deliveryLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, nil))
}

func checkDeliveryLog(t *testing.T, buf *bytes.Buffer, want map[string]any) {
	t.Helper()
	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("expected one delivery log entry: %v", err)
	}
	for key, value := range want {
		if record[key] != value {
			t.Errorf("unexpected delivery log field %q, want %v", key, value)
		}
	}
	for _, sensitive := range []string{"marker", "://", "@", "bot-token", "chat-id"} {
		if strings.Contains(buf.String(), sensitive) {
			t.Fatalf("delivery log leaked sensitive data")
		}
	}
	buf.Reset()
}

func TestAC2AC3DeliveryFailureAndAbandonment(t *testing.T) {
	var logs bytes.Buffer
	sender := &recordingSender{err: errors.New("https://marker.invalid bot-token chat-id")}
	var view settings.Settings
	view.Notify.Telegram = settings.ChannelConfig{On: true, To: "chat-id"}
	s := Store{Logger: deliveryLogger(&logs), Sender: sender, Settings: preferenceStub{view: view, secret: "bot-token"}}
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	d := Delivery{Channel: "telegram", Status: "pending", CreatedAt: now, Attempts: 1}
	if _, err := s.settle(t.Context(), deliveryTx{}, d, now); err != nil {
		t.Fatal(err)
	}
	if sender.secret != "bot-token" || sender.to != "chat-id" {
		t.Fatal("configured sender was not called")
	}
	checkDeliveryLog(t, &logs, map[string]any{
		"level": "WARN", "msg": "notification delivery attempt failed", "channel": "telegram",
		"attempt": float64(2), "error": "transport_failed", "status": "pending",
		"created_at": "2026-12-17T10:00:00Z", "last_attempt": "2026-12-17T10:00:00Z", "next_attempt_at": "2026-12-17T10:02:00Z",
	})
	d.Attempts = 2
	d.LastAttempt = &now
	if _, err := s.settle(t.Context(), deliveryTx{}, d, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	checkDeliveryLog(t, &logs, map[string]any{
		"level": "WARN", "msg": "notification delivery abandoned", "channel": "telegram",
		"attempt": float64(2), "error": "expired", "status": "failed", "next_attempt_at": nil,
	})
}

func TestAC2AC3DeliveryCommitFailure(t *testing.T) {
	var logs bytes.Buffer
	view := settings.Settings{}
	view.Notify.Webhook = settings.ChannelConfig{On: true}
	s := Store{Logger: deliveryLogger(&logs), Sender: &recordingSender{err: ErrSend}, Settings: preferenceStub{view: view, secret: "https://marker.invalid"}}
	now := time.Now().UTC()
	d := Delivery{Channel: "webhook", Status: "pending", CreatedAt: now}
	tx := deliveryTx{execErr: errors.New("marker")}
	if ok, err := s.settle(t.Context(), tx, d, now); ok || !errors.Is(err, tx.execErr) {
		t.Fatal("failed update must not commit")
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "recorded": false, "attempt": float64(1), "status": nil, "next_attempt_at": nil, "error": "transport_failed"})
	tx = deliveryTx{commitErr: errors.New("marker")}
	if ok, err := s.settle(t.Context(), tx, d, now); !ok || !errors.Is(err, tx.commitErr) {
		t.Fatal("commit failure not reported")
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "recorded": false, "attempt": float64(1), "status": nil, "next_attempt_at": nil, "error": "transport_failed"})
	if _, err := s.settle(t.Context(), tx, d, now.Add(24*time.Hour)); err == nil || logs.Len() != 0 {
		t.Fatal("failed commit cannot establish abandonment")
	}
}

func TestAC2AC3AC4DeliveryServiceTransitions(t *testing.T) {
	now := time.Now().UTC()
	var logs bytes.Buffer
	s := Store{Logger: deliveryLogger(&logs)}
	d := Delivery{Channel: "telegram", Status: "pending", CreatedAt: now, serviceRoute: true}
	o, err := s.decide(t.Context(), nil, d, now)
	if err != nil {
		t.Fatal(err)
	}
	s.logDelivery(t.Context(), d, o, true)
	checkDeliveryLog(t, &logs, map[string]any{"msg": "notification delivery held", "attempt": float64(0), "error": "service_unconfigured"})
	d.Error = o.safeError
	s.logDelivery(t.Context(), d, o, true)
	s.logDelivery(t.Context(), d, quietHold(d, now), true)
	if logs.Len() != 0 {
		t.Fatal("repeated holds generated warnings")
	}
	for _, c := range []struct{ status, msg, reason string }{
		{"accepted", "notification delivery submitted", ""},
		{"failed", "notification delivery abandoned", "receipt_failed"},
		{"uncertain", "notification delivery uncertain", "receipt_uncertain"},
	} {
		o := serviceReceiptOutcome(d, now, serviceReceipt{Status: c.status, Reason: "marker"})
		s.logDelivery(t.Context(), d, o, true)
		want := map[string]any{"msg": c.msg, "attempt": float64(1), "status": o.status}
		if c.reason != "" {
			want["error"] = c.reason
			want["level"] = "WARN"
		}
		checkDeliveryLog(t, &logs, want)
	}
}

func TestAC3ChannelAndSenderDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	s := Store{Logger: deliveryLogger(&logs), Settings: preferenceStub{getErr: errors.New("marker")}}
	now := time.Now().UTC()
	d := Delivery{Channel: "marker", Status: "pending", CreatedAt: now}
	if _, err := s.settle(t.Context(), deliveryTx{}, d, now); err != nil {
		t.Fatal(err)
	}
	checkDeliveryLog(t, &logs, map[string]any{"error": "channel_configuration", "channel": ""})
	if got := sendReason((&Transport{}).sendHTTP(t.Context(), "webhook", "marker", make(chan string))); got != "http_payload" {
		t.Fatalf("unexpected classification %q", got)
	}
}

func TestAC2RoutineDeliveryDoesNotWarn(t *testing.T) {
	var logs bytes.Buffer
	s := Store{Logger: deliveryLogger(&logs)}
	d := Delivery{Status: "submitted", Channel: "telegram"}
	for _, status := range []string{"processing", "delivered"} {
		o := serviceReceiptOutcome(d, time.Now(), serviceReceipt{Status: status})
		s.logDelivery(t.Context(), d, o, true)
	}
	if logs.Len() != 0 {
		t.Fatal("routine poll or success generated a log")
	}
	s.Logger = nil
	s.logDelivery(t.Context(), d, serviceRetry(d, time.Now(), ErrSend), true)
}

func TestAC2AC3DeliveryPreparation(t *testing.T) {
	now := time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC) // Midnight in the default quiet window.
	event := "marker"
	d := Delivery{Channel: "telegram", Status: "pending", CreatedAt: now, EventID: &event}
	var view settings.Settings
	view.Notify.Telegram = settings.ChannelConfig{On: true, To: "chat-id"}
	var logs bytes.Buffer
	s := Store{Settings: preferenceStub{view: view, secret: "marker"}, Logger: deliveryLogger(&logs), Service: &ServiceClient{URL: "https://marker.invalid"}}
	tx := deliveryTx{queryErr: errors.New("marker")}
	if ok, err := s.settle(t.Context(), tx, d, now); ok || !errors.Is(err, tx.queryErr) || logs.Len() != 0 {
		t.Fatal("a failed lookup is not a delivery attempt")
	}
	if _, err := s.settle(t.Context(), deliveryTx{}, d, now.Add(9*time.Hour)); err != nil {
		t.Fatal(err)
	}
	checkDeliveryLog(t, &logs, map[string]any{"error": "render_failed", "attempt": float64(1)})
	d.serviceRoute = true
	for _, test := range []struct {
		at     time.Time
		reason string
	}{
		{now, "quiet_hours"}, {now.Add(9 * time.Hour), "preparation_unavailable"}, {now.Add(24 * time.Hour), "submission_expired"},
	} {
		o, err := s.decide(t.Context(), deliveryTx{}, d, test.at)
		if err != nil || o.reason != test.reason {
			t.Fatalf("expected %s", test.reason)
		}
	}
	d.EventID = nil
	view.CenterURL = strings.Repeat("a", 4097)
	s.Settings = preferenceStub{view: view}
	o, err := s.decide(t.Context(), deliveryTx{}, d, now)
	if err != nil || o.reason != "payload_invalid" {
		t.Fatal("oversized service payload was not classified")
	}
}

func TestAC2AC3DeliverySubmissionHolds(t *testing.T) {
	now := time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC)
	s := Store{Settings: preferenceStub{}, Service: &ServiceClient{URL: "https://marker.invalid"}}
	text := "marker"
	binding := s.Service.bindingHash()
	for _, tc := range []struct {
		reason             string
		status             string
		destination, event *string
		hash               []byte
	}{
		{"binding_missing", "pending", nil, nil, nil},
		{"identity_changed", "pending", &text, nil, make([]byte, len(binding))},
		{"quiet_hours", "pending", &text, &text, binding[:]},
		{"channel_disabled", "pending", &text, nil, binding[:]},
		{"receipt_id_missing", "submitted", &text, nil, binding[:]},
	} {
		d := Delivery{CreatedAt: now, Channel: "telegram", Status: tc.status, serviceRoute: true, serviceText: &text, serviceDestinationID: tc.destination, serviceBindingHash: tc.hash, EventID: tc.event}
		o, err := s.decide(t.Context(), deliveryTx{}, d, now)
		if err != nil || o.reason != tc.reason || o.attempts != 0 {
			t.Errorf("expected %s with no attempt", tc.reason)
		}
	}
	d := Delivery{CreatedAt: now, Channel: "telegram", Status: "pending", serviceRoute: true}
	if o, stop, err := s.checkServiceSubmission(t.Context(), deliveryTx{}, d, now); err != nil || !stop || o.reason != "payload_missing" {
		t.Fatal("missing payload must block a POST")
	}
}

func TestAC2AC3ServiceResponseFailures(t *testing.T) {
	const id = "20000000-0000-4000-8000-000000000001"
	now := time.Now().UTC()
	var view settings.Settings
	view.Notify.Telegram.On = true
	s := Store{Settings: preferenceStub{view: view}}
	for _, tc := range []struct {
		status int
		reason string
		poll   bool
	}{
		{http.StatusNotFound, "receipt_missing", true},
		{http.StatusOK, "receipt_mismatch", true},
		{http.StatusConflict, "idempotency_conflict", false},
		{http.StatusForbidden, "submission_rejected", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"id":"20000000-0000-4000-8000-000000000002","status":"accepted","reason":"marker"}`))
			}))
			defer remote.Close()
			s.Service = &ServiceClient{URL: remote.URL, Key: "marker"}
			binding := s.Service.bindingHash()
			text, destination := "marker", id
			d := Delivery{ID: id, Channel: "telegram", CreatedAt: now, Status: "pending", serviceRoute: true, serviceText: &text, serviceBindingHash: binding[:], serviceDestinationID: &destination, serviceMayHavePosted: true}
			if tc.poll {
				d.Status = "submitted"
				d.serviceReceiptID = &destination
			}
			var logs bytes.Buffer
			s.Logger = deliveryLogger(&logs)
			if _, err := s.settle(t.Context(), deliveryTx{}, d, now); err != nil {
				t.Fatal(err)
			}
			checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "error": tc.reason, "attempt": float64(1)})
		})
	}
}

func TestAC2AC3UnrecordedProviderResult(t *testing.T) {
	const id = "20000000-0000-4000-8000-000000000001"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Error("unexpected request")
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"20000000-0000-4000-8000-000000000002","status":"accepted","reason":"marker"}`))
	}))
	defer remote.Close()
	var view settings.Settings
	view.Notify.Telegram = settings.ChannelConfig{On: true, To: "chat-id"}
	s := Store{Settings: preferenceStub{view: view, secret: "bot-token"}, Sender: &recordingSender{}, Service: &ServiceClient{URL: remote.URL, Key: "marker"}}
	binding := s.Service.bindingHash()
	text, destination := "marker", id
	now := time.Now().UTC()
	failure := errors.New("marker")
	for _, route := range []string{"direct", "shared"} {
		for _, phase := range []string{"update", "commit"} {
			t.Run(route+"/"+phase, func(t *testing.T) {
				d := Delivery{ID: id, Channel: "telegram", Status: "pending", CreatedAt: now}
				if route == "shared" {
					d.serviceRoute = true
					d.serviceText = &text
					d.serviceMayHavePosted = true
					d.serviceBindingHash = binding[:]
					d.serviceDestinationID = &destination
				}
				tx := deliveryTx{execErr: failure}
				if phase == "commit" {
					tx = deliveryTx{commitErr: failure}
				}
				var logs bytes.Buffer
				s.Logger = deliveryLogger(&logs)
				if claimed, err := s.settle(t.Context(), tx, d, now); claimed != (phase == "commit") || !errors.Is(err, failure) {
					t.Fatal("persistence failure was not propagated")
				}
				checkDeliveryLog(t, &logs, map[string]any{
					"level": "WARN", "msg": "notification delivery record failed", "error": "record_failed", "channel": "telegram", "attempt": float64(1),
					"recorded": false, "status": nil, "next_attempt_at": nil,
				})
			})
		}
	}
}

func TestAC2AC3WrappedSenderReason(t *testing.T) {
	for _, tc := range []struct {
		phase sendFailure
		want  string
	}{
		{"smtp_rcpt", "smtp_rcpt"},
		{"marker", "transport_failed"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var logs bytes.Buffer
			var view settings.Settings
			view.Notify.Email = settings.ChannelConfig{On: true, To: "marker@example.invalid"}
			sender := &recordingSender{err: fmt.Errorf("marker: %w", tc.phase)}
			s := Store{Logger: deliveryLogger(&logs), Sender: sender, Settings: preferenceStub{view: view}}
			now := time.Now().UTC()
			d := Delivery{Channel: "email", Status: "pending", CreatedAt: now}
			if _, err := s.settle(t.Context(), deliveryTx{}, d, now); err != nil {
				t.Fatal(err)
			}
			checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "msg": "notification delivery attempt failed", "error": tc.want, "status": "pending"})
		})
	}
}

func TestAC2AC3QuietHoldKeepsLastFailure(t *testing.T) {
	start := time.Date(2026, 12, 17, 16, 3, 18, 0, time.UTC)
	for _, tc := range []struct {
		name             string
		shared           bool
		attempts, streak int
		wantFailure      bool
	}{
		{"first direct hold", false, 0, 0, false},
		{"direct retry", false, 13, 0, true},
		{"first shared hold", true, 0, 0, false},
		{"shared retry", true, 1, 1, true},
		{"shared hold without failure streak", true, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			now := start
			worker := Store{Logger: deliveryLogger(&logs), Service: &ServiceClient{URL: "https://marker.invalid"}}
			d := Delivery{Channel: "email", Status: "pending", EventID: new("event"), CreatedAt: now.Add(-8 * time.Hour), Attempts: tc.attempts, Error: new("marker"), serviceFailureStreak: tc.streak}
			if tc.attempts > 0 {
				d.LastAttempt = new(now.Add(-time.Hour))
			}
			if tc.shared {
				d.Channel, d.serviceRoute = "telegram", true
				if tc.attempts > 0 {
					hash := worker.Service.bindingHash()
					d.serviceBindingHash, d.serviceText, d.serviceDestinationID = hash[:], new("marker"), new("marker")
				}
			}
			for range 2 {
				o, err := worker.decide(t.Context(), deliveryTx{}, d, now)
				if err != nil {
					t.Fatal(err)
				}
				checkQuietRetry(t, d, o, now, tc.wantFailure)
				worker.logDelivery(t.Context(), d, o, true)
				d.Error = o.safeError
				now = o.next
			}
			if logs.Len() != 0 {
				t.Error("quiet polls should not report another attempt")
			}
		})
	}
}

func checkQuietRetry(t *testing.T, d Delivery, o settleOutcome, now time.Time, wantFailure bool) {
	t.Helper()
	if o.status != "pending" || o.reason != "quiet_hours" || o.attemptErr != nil || o.attempts != d.Attempts || o.last != d.LastAttempt || !o.next.Equal(now.Add(time.Minute)) {
		t.Fatal("quiet check changed attempt history or retry time")
	}
	if (o.safeError != nil) != wantFailure || (o.safeError != nil && *o.safeError != "notification attempt failed") {
		t.Fatal("expected a fixed failure only for a previously failed delivery")
	}
}
