//go:build integration

package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/settings"
)

type forbiddenDirectSender struct{ t *testing.T }

func (f forbiddenDirectSender) Send(context.Context, string, string, string, string) error {
	f.t.Error("direct Telegram transport called while shared service is enabled")
	return ErrSend
}

type countingDirectSender struct{ calls int }

func (s *countingDirectSender) Send(context.Context, string, string, string, string) error {
	s.calls++
	return nil
}

func TestAC1SharedTelegramAlertRolloutPinsExistingDirectRows(t *testing.T) {
	p, ctx := database(t)
	const destination = "10000000-0000-4000-8000-000000000001"
	const receiptID = "20000000-0000-4000-8000-000000000001"
	posts := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"` + receiptID + `","status":"accepted"}`))
	}))
	defer remote.Close()
	now := time.Now().UTC()
	const oldID = "30000000-0000-4000-8000-000000000001"
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,attempts,created_at,next_attempt_at)
		VALUES($1,'telegram','pending',1,$2,$2)`, oldID, now)
	view := settings.Settings{Notify: settings.NotificationSettings{Telegram: settings.ChannelConfig{On: true, To: "legacy-chat"}}}
	sender := &countingDirectSender{}
	worker := &Store{DB: p, Settings: preferenceStub{view: view, secret: "legacy-token"}, Sender: sender,
		Service: &ServiceClient{URL: remote.URL, Key: "producer-key", DestinationID: destination}, Now: func() time.Time { return now }}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("legacy dispatch: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, oldID); got.Status != "sent" || sender.calls != 1 || posts != 0 {
		t.Fatalf("legacy row switched transport: status=%s direct=%d service=%d", got.Status, sender.calls, posts)
	}
	if _, err := (&EventStore{DB: p}).UpdateEvent(ctx, "test.success", EventPatch{Channels: []string{"telegram"}}); err != nil {
		t.Fatal("route template test to Telegram", err)
	}
	newRow, err := worker.TestNotificationEvent(ctx, "test.success", "telegram")
	if err != nil {
		t.Fatal(err)
	}
	var routed bool
	if err := p.QueryRow(ctx, `SELECT service_route FROM notification_deliveries WHERE id=$1`, newRow.ID).Scan(&routed); err != nil || !routed {
		t.Fatalf("new row did not pin service route: %v", err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("service stage: %t %v", ok, err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("durable POST marker: %t %v", ok, err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("service submit: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, newRow.ID); got.Status != "submitted" || posts != 1 || sender.calls != 1 {
		t.Fatalf("new row route: status=%s direct=%d service=%d", got.Status, sender.calls, posts)
	}
}

func TestSharedTelegramStoppedChannelHoldsStagedPayload(t *testing.T) {
	p, ctx := database(t)
	posts := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"20000000-0000-4000-8000-000000000002","status":"accepted"}`))
	}))
	defer remote.Close()
	now := time.Now().UTC()
	view := settings.Settings{Notify: settings.NotificationSettings{Telegram: settings.ChannelConfig{On: true}}}
	worker := &Store{DB: p, Settings: preferenceStub{view: view}, Sender: forbiddenDirectSender{t},
		Service: &ServiceClient{URL: remote.URL, Key: "producer-key", DestinationID: "10000000-0000-4000-8000-000000000001"}, Now: func() time.Time { return now }}
	d, err := worker.Test(ctx, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("stage: %t %v", ok, err)
	}
	view.Notify.Telegram.On = false
	worker.Settings = preferenceStub{view: view}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("disabled channel: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, d.ID); got.Status != "pending" || posts != 0 {
		t.Fatalf("disabled channel sent anyway: status=%s posts=%d", got.Status, posts)
	}
	now = now.Add(time.Hour)
	view.Notify.Telegram.On = true
	worker.Settings = preferenceStub{view: view}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("resumed POST marker: %t %v", ok, err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("resumed channel: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, d.ID); got.Status != "submitted" || posts != 1 {
		t.Fatalf("resumed channel result: status=%s posts=%d", got.Status, posts)
	}
}

func TestSharedTelegramExplicitRejectionRemainsRecoverable(t *testing.T) {
	p, ctx := database(t)
	var grantRestored atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !grantRestored.Load() {
			http.Error(w, "marker", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"id":"20000000-0000-4000-8000-000000000040","status":"accepted"}`))
	}))
	defer remote.Close()
	now := time.Now().UTC()
	view := settings.Settings{Notify: settings.NotificationSettings{Telegram: settings.ChannelConfig{On: true}}}
	var logs bytes.Buffer
	worker := &Store{DB: p, Logger: deliveryLogger(&logs), Settings: preferenceStub{view: view}, Sender: forbiddenDirectSender{t},
		Service: &ServiceClient{URL: remote.URL, Key: "marker", DestinationID: "10000000-0000-4000-8000-000000000001"}, Now: func() time.Time { return now }}
	d, err := worker.Test(ctx, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if ok, err := worker.Dispatch(ctx); !ok || err != nil {
			t.Fatalf("dispatch: %t %v", ok, err)
		}
	}
	got, err := worker.Delivery(ctx, d.ID)
	var payload *string
	if err := p.QueryRow(ctx, `SELECT service_text FROM notification_deliveries WHERE id=$1`, d.ID).Scan(&payload); err != nil || payload == nil {
		t.Fatalf("rejected work must retain payload for recovery: %v", err)
	}
	if err != nil || got.Status != "pending" || got.Error == nil || !strings.Contains(*got.Error, "HTTP 403") {
		t.Fatalf("known rejection must stay recoverable with safe reason: %+v %v", got, err)
	}
	if ok, err := worker.Dispatch(ctx); ok || err != nil {
		t.Fatal("rejected submission was retried before its due time", err)
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "msg": "notification delivery attempt failed", "error": "submission_rejected", "attempt": float64(1), "channel": "telegram", "status": "pending"})
	grantRestored.Store(true)
	now = now.Add(time.Hour)
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("retry after grant restored: %t %v", ok, err)
	}
	if got, err := worker.Delivery(ctx, d.ID); err != nil || got.Status != "submitted" {
		t.Fatalf("restored grant did not recover pending work: %+v %v", got, err)
	}
}

func TestSharedTelegramRepeatedOutageEscalates(t *testing.T) {
	p, ctx := database(t)
	const deliveryID = "30000000-0000-4000-8000-000000000020"
	const eventID = "30000000-0000-4000-8000-000000000021"
	const nodeID = "30000000-0000-4000-8000-000000000022"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer remote.Close()
	service := &ServiceClient{URL: remote.URL, Key: "producer-key", DestinationID: "10000000-0000-4000-8000-000000000001"}
	binding := service.bindingHash()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	execute(t, p, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES($1,'Fiber',100,50)`, nodeID)
	execute(t, p, `INSERT INTO alert_events(id,node_id,severity,ts,title,detail,acked,event_key,payload)
		VALUES($1,$2,'info',$3,'Test success','Sample',true,'test.success','{"node":"Fiber"}')`, eventID, nodeID, now)
	execute(t, p, `INSERT INTO notification_deliveries(id,event_id,channel,service_route,service_may_have_posted,service_text,service_destination_id,service_binding_hash,created_at,next_attempt_at)
		VALUES($1,$2,'telegram',true,true,'alert text',$3,$4,$5,$5)`, deliveryID, eventID, service.DestinationID, binding[:], now)
	worker := &Store{DB: p, Settings: escalationSettings{}, Sender: forbiddenDirectSender{t}, Service: service, Now: func() time.Time { return now }}
	for range 3 {
		if ok, err := worker.Dispatch(ctx); !ok || err != nil {
			t.Fatalf("outage retry: %t %v", ok, err)
		}
		now = now.Add(time.Hour)
	}
	var escalated *time.Time
	if err := p.QueryRow(ctx, `SELECT escalated_at FROM notification_deliveries WHERE id=$1`, deliveryID).Scan(&escalated); err != nil || escalated == nil {
		t.Fatalf("shared-service outage did not escalate: %v", err)
	}
	var channel string
	if err := p.QueryRow(ctx, `SELECT o.channels[1] FROM alert_notification_outbox o JOIN alert_events e ON e.id=o.event_id WHERE e.event_key='platform.delivery_failing'`).Scan(&channel); err != nil || channel != "email" {
		t.Fatalf("escalation route=%q: %v", channel, err)
	}
}

func TestSharedTelegramSubmissionExpiresDuringQuietHours(t *testing.T) {
	p, ctx := database(t)
	now := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC) // 01:00 in Ho Chi Minh City.
	const eventID = "30000000-0000-4000-8000-000000000051"
	const nodeID = "30000000-0000-4000-8000-000000000052"
	const deliveryID = "30000000-0000-4000-8000-000000000053"
	execute(t, p, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES($1,'Fiber',100,50)`, nodeID)
	execute(t, p, `INSERT INTO alert_events(id,node_id,severity,ts,title) VALUES($1,$2,'warn',$3,'Alert')`, eventID, nodeID, now)
	execute(t, p, `INSERT INTO settings(key,value) VALUES ('notifyQuietStart','"22:00"'),('notifyQuietEnd','"07:00"'),('notifyQuietTimezone','"Asia/Ho_Chi_Minh"')
		ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`)
	service := &ServiceClient{URL: "http://127.0.0.1:1", Key: "producer-key", DestinationID: "10000000-0000-4000-8000-000000000001"}
	binding := service.bindingHash()
	execute(t, p, `INSERT INTO notification_deliveries(id,event_id,channel,service_route,service_may_have_posted,service_text,service_destination_id,service_binding_hash,created_at,next_attempt_at)
		VALUES($1,$2,'telegram',true,true,'alert text',$3,$4,$5,$6)`, deliveryID, eventID, service.DestinationID, binding[:], now.Add(-24*time.Hour), now)
	worker := &Store{DB: p, Settings: escalationSettings{}, Service: service, Now: func() time.Time { return now }}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("expired dispatch: %t %v", ok, err)
	}
	if got, err := worker.Delivery(ctx, deliveryID); err != nil || got.Status != "uncertain" {
		t.Fatalf("expired alert remained held by quiet hours: %+v %v", got, err)
	}
}

func TestSharedTelegramPollEscalatesOnlyConsecutiveFailures(t *testing.T) {
	p, ctx := database(t)
	const deliveryID = "30000000-0000-4000-8000-000000000061"
	const eventID = "30000000-0000-4000-8000-000000000062"
	const nodeID = "30000000-0000-4000-8000-000000000063"
	const receiptID = "20000000-0000-4000-8000-000000000061"
	var healthy atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + receiptID + `","status":"processing"}`))
	}))
	defer remote.Close()
	service := &ServiceClient{URL: remote.URL, Key: "producer-key", DestinationID: "10000000-0000-4000-8000-000000000001"}
	binding := service.bindingHash()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	execute(t, p, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES($1,'Fiber',100,50)`, nodeID)
	execute(t, p, `INSERT INTO alert_events(id,node_id,severity,ts,title,detail,acked,event_key,payload)
		VALUES($1,$2,'info',$3,'Test success','Sample',true,'test.success','{"node":"Fiber"}')`, eventID, nodeID, now)
	execute(t, p, `INSERT INTO notification_deliveries(id,event_id,channel,status,attempts,service_route,service_may_have_posted,service_receipt_id,service_destination_id,service_binding_hash,created_at,next_attempt_at)
		VALUES($1,$2,'telegram','submitted',3,true,true,$3,$4,$5,$6,$6)`, deliveryID, eventID, receiptID, service.DestinationID, binding[:], now)
	worker := &Store{DB: p, Settings: escalationSettings{}, Service: service, Now: func() time.Time { return now }}
	check := func(wantStreak int, wantEscalation bool) {
		t.Helper()
		if ok, err := worker.Dispatch(ctx); !ok || err != nil {
			t.Fatalf("poll dispatch: %t %v", ok, err)
		}
		var streak, attempts int
		var escalated *time.Time
		if err := p.QueryRow(ctx, `SELECT service_failure_streak,attempts,escalated_at FROM notification_deliveries WHERE id=$1`, deliveryID).Scan(&streak, &attempts, &escalated); err != nil {
			t.Fatal(err)
		}
		if streak != wantStreak || (escalated != nil) != wantEscalation || attempts < 4 {
			t.Fatalf("streak=%d attempts=%d escalated=%v, want streak=%d escalated=%v", streak, attempts, escalated, wantStreak, wantEscalation)
		}
		now = now.Add(time.Hour)
	}
	check(1, false) // Three prior successful attempts do not make one poll error an escalation.
	healthy.Store(true)
	check(0, false) // Processing is progress and resets the failure streak.
	healthy.Store(false)
	check(1, false)
	check(2, false)
	check(3, true)
}

func TestAC2AC3SharedTelegramServiceLostReplyAndRestart(t *testing.T) {
	p, ctx := database(t)
	const destination = "10000000-0000-4000-8000-000000000001"
	const receiptID = "20000000-0000-4000-8000-000000000002"
	execute(t, p, `INSERT INTO settings(key,value) VALUES('display',$1)`, []byte(`{"centerUrl":"https://dashboard.example","notify":{"telegram":{"on":true}}}`))
	cipher, err := settings.NewCipherFromKey([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	prefs := settings.NewPostgresStore(p, cipher, settings.Defaults("https://dashboard.example"))
	var mu sync.Mutex
	var posts int
	var gets int
	var firstKey, firstText string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-producer-key" {
			t.Errorf("missing producer auth")
		}
		if r.Method == http.MethodPost {
			var input struct {
				DestinationID string `json:"destination_id"`
				Text          string `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if input.DestinationID != destination {
				t.Errorf("destination=%q", input.DestinationID)
			}
			mu.Lock()
			posts++
			if posts == 1 {
				firstKey, firstText = r.Header.Get("Idempotency-Key"), input.Text
			}
			if firstKey != r.Header.Get("Idempotency-Key") || firstText != input.Text {
				t.Error("POST replay changed key or text")
			}
			first := posts == 1
			mu.Unlock()
			if first {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close() // The remote accepted the key, but Speedtest lost the reply.
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"` + receiptID + `","status":"accepted","accepted_at":"2026-11-30T00:00:00Z"}`))
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/producer/notifications/"+receiptID {
			t.Errorf("unexpected receipt request %s %s", r.Method, r.URL.Path)
		}
		mu.Lock()
		gets++
		status := "processing"
		if gets > 1 {
			status = "delivered"
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"id":"` + receiptID + `","status":"` + status + `","accepted_at":"2026-11-30T00:00:00Z"}`))
	}))
	defer remote.Close()
	now := time.Now().UTC()
	var logs bytes.Buffer
	makeWorker := func() *Store {
		return &Store{DB: p, Logger: deliveryLogger(&logs), Settings: prefs, Sender: forbiddenDirectSender{t}, Service: &ServiceClient{URL: remote.URL, Key: "test-producer-key", DestinationID: destination}, Now: func() time.Time { return now }}
	}
	worker := makeWorker()
	delivery, err := worker.Test(ctx, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("payload stage: %t %v", ok, err)
	}
	var stored *string
	if err := p.QueryRow(ctx, `SELECT service_text FROM notification_deliveries WHERE id=$1`, delivery.ID).Scan(&stored); err != nil || stored == nil {
		t.Fatalf("text was not committed before POST: %v", err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("durable POST marker: %t %v", ok, err)
	}
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("lost POST reply: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, delivery.ID); got.Status != "pending" {
		t.Fatalf("lost reply status=%s", got.Status)
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "error": "service_unavailable", "attempt": float64(1), "status": "pending"})
	now = now.Add(2 * time.Minute)
	worker = makeWorker() // Simulate a restarted worker with only durable database state.
	worker.Service.Key = "different-producer-key"
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("changed producer binding: %t %v", ok, err)
	}
	mu.Lock()
	if posts != 1 {
		t.Errorf("changed producer key caused a second POST")
	}
	mu.Unlock()
	checkDeliveryLog(t, &logs, map[string]any{"level": "WARN", "msg": "notification delivery held", "error": "identity_changed", "attempt": float64(1)})
	now = now.Add(time.Hour)
	worker.Service.Key = "test-producer-key"
	worker.Service.DestinationID = "10000000-0000-4000-8000-000000000099" // New config must not change this row's payload.
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("replay: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, delivery.ID); got.Status != "submitted" {
		t.Fatalf("accepted status=%s, want submitted", got.Status)
	}
	if err := p.QueryRow(ctx, `SELECT service_text FROM notification_deliveries WHERE id=$1`, delivery.ID).Scan(&stored); err != nil || stored != nil {
		t.Fatalf("accepted payload should be cleared after receipt: %v", err)
	}
	now = now.Add(time.Minute)
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("receipt poll: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, delivery.ID); got.Status != "submitted" {
		t.Fatalf("processing status=%s", got.Status)
	}
	checkDeliveryLog(t, &logs, map[string]any{"level": "INFO", "msg": "notification delivery submitted", "status": "submitted", "attempt": float64(2)})
	now = now.Add(time.Minute)
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("delivered receipt poll: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, delivery.ID); got.Status != "sent" {
		t.Fatalf("delivered status=%s", got.Status)
	}
	mu.Lock()
	defer mu.Unlock()
	if posts != 2 || firstKey != delivery.ID {
		t.Fatalf("posts=%d key=%q", posts, firstKey)
	}
}

func TestAC3SharedTelegramServiceUncertainOutcomesAndDisabledMode(t *testing.T) {
	p, ctx := database(t)
	execute(t, p, `INSERT INTO settings(key,value) VALUES('display',$1)`, []byte(`{"notify":{"telegram":{"on":true}}}`))
	cipher, err := settings.NewCipherFromKey([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	prefs := settings.NewPostgresStore(p, cipher, settings.Defaults("https://dashboard.example"))
	const receiptID = "20000000-0000-4000-8000-000000000003"
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusConflict)
	}))
	defer remote.Close()
	now := time.Now().UTC()
	service := &ServiceClient{URL: remote.URL, Key: "test-producer-key", DestinationID: "10000000-0000-4000-8000-000000000001"}
	worker := &Store{DB: p, Settings: prefs, Sender: forbiddenDirectSender{t}, Service: service, Now: func() time.Time { return now }}
	binding := service.bindingHash()
	const submittedID = "30000000-0000-4000-8000-000000000003"
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,service_route,service_may_have_posted,service_text,service_receipt_id,service_destination_id,service_binding_hash,created_at,next_attempt_at)
		VALUES($1,'telegram','submitted',true,true,'text',$2,$3,$4,$5,$5)`, submittedID, receiptID, service.DestinationID, binding[:], now)
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("missing receipt: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, submittedID); got.Status != "uncertain" {
		t.Fatalf("missing receipt status=%s", got.Status)
	}
	const pendingID = "30000000-0000-4000-8000-000000000004"
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,service_route,service_may_have_posted,service_text,service_destination_id,service_binding_hash,created_at,next_attempt_at)
		VALUES($1,'telegram','pending',true,true,'text',$2,$3,$4,$4)`, pendingID, service.DestinationID, binding[:], now)
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("idempotency conflict: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, pendingID); got.Status != "uncertain" {
		t.Fatalf("conflict status=%s", got.Status)
	}
	const disabledID = "30000000-0000-4000-8000-000000000005"
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,service_route,service_text,service_destination_id,service_binding_hash,created_at,next_attempt_at)
		VALUES($1,'telegram','pending',true,'text',$2,$3,$4,$4)`, disabledID, service.DestinationID, binding[:], now)
	worker.Service = nil
	if ok, err := worker.Dispatch(ctx); !ok || err != nil {
		t.Fatalf("disabled service: %t %v", ok, err)
	}
	if got, _ := worker.Delivery(ctx, disabledID); got.Status != "pending" {
		t.Fatalf("disabled service status=%s", got.Status)
	}
}

func TestSharedTelegramMigrationRollbackGuard(t *testing.T) {
	p, ctx := database(t)
	// Pin the schema to migration 39: Migrate(..., "down") only rolls back the newest version, so a later
	// migration would make it silently target that one and bypass the guard under test.
	if err := db.MigrateDownTo(ctx, p, 39); err != nil {
		t.Fatal("pin schema to migration 39:", err)
	}
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,service_route,service_text,service_destination_id,service_binding_hash)
		VALUES('30000000-0000-4000-8000-000000000006','telegram',true,'possibly accepted','10000000-0000-4000-8000-000000000001',decode(repeat('00',32),'hex'))`)
	if err := db.Migrate(ctx, p, "down"); err == nil {
		t.Fatal("rollback must refuse a delivery that may already be accepted")
	}
	execute(t, p, `DELETE FROM notification_deliveries`)
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,service_route) VALUES('30000000-0000-4000-8000-000000000007','telegram',true)`)
	if err := db.Migrate(ctx, p, "down"); err == nil {
		t.Fatal("rollback must refuse a service-routed delivery before its payload is staged")
	}
	execute(t, p, `DELETE FROM notification_deliveries`)
	if err := db.Migrate(ctx, p, "down"); err != nil {
		t.Fatal("safe rollback:", err)
	}
	if err := db.Migrate(ctx, p, "up"); err != nil {
		t.Fatal("reapply:", err)
	}
	var columnExists bool
	if err := p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_name='notification_deliveries' AND column_name='service_receipt_id')`).Scan(&columnExists); err != nil || !columnExists {
		t.Fatal("migration reapply did not restore receipt column", err)
	}
}

func TestAC2SharedTelegramConflictSettlesWithoutRepeatPost(t *testing.T) {
	const deliveryID = "30000000-0000-4000-8000-000000000071"
	for _, tc := range []struct {
		name   string
		seeded bool
	}{
		{"seeded control", true},
		{"missing seed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ctx := database(t)
			var posts atomic.Int32
			var mu sync.Mutex
			var keys []string
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					mu.Lock()
					keys = append(keys, r.Header.Get("Idempotency-Key"))
					mu.Unlock()
				}
				w.WriteHeader(http.StatusConflict)
			}))
			defer remote.Close()
			service := &ServiceClient{URL: remote.URL, Key: "producer-key", DestinationID: "10000000-0000-4000-8000-000000000001"}
			binding := service.bindingHash()
			now := time.Now().UTC()
			execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,service_route,service_may_have_posted,service_text,service_destination_id,service_binding_hash,created_at,next_attempt_at)
				VALUES($1,'telegram','pending',true,true,'alert text',$2,$3,$4,$4)`, deliveryID, service.DestinationID, binding[:], now)
			worker := &Store{DB: p, Settings: escalationSettings{}, Sender: forbiddenDirectSender{t}, Service: service, Now: func() time.Time { return now }}
			if !tc.seeded {
				// Missing-seed case: the terminal outcome must persist and the transition must still be counted.
				execute(t, p, `DELETE FROM notification_delivery_transitions WHERE outcome='uncertain'`)
			}
			before, err := worker.Delivery(ctx, deliveryID)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := worker.Dispatch(ctx); !ok || err != nil {
				t.Fatalf("conflict dispatch: ok=%t err=%v", ok, err)
			}
			mu.Lock()
			if posts.Load() != 1 || len(keys) != 1 || keys[0] != deliveryID {
				t.Errorf("first dispatch: posts=%d keys=%v, want one POST keyed %s", posts.Load(), keys, deliveryID)
			}
			mu.Unlock()
			var status string
			var mayHavePosted bool
			if err := p.QueryRow(ctx, `SELECT status,service_may_have_posted FROM notification_deliveries WHERE id=$1`, deliveryID).Scan(&status, &mayHavePosted); err != nil {
				t.Fatal(err)
			}
			if status != "uncertain" || !mayHavePosted {
				t.Fatalf("status=%s may_have_posted=%t, want uncertain and true", status, mayHavePosted)
			}
			// A later dispatch must not add another POST at the same key. This shows no repeat POST, not absence of duplicate delivery.
			now = now.Add(time.Hour)
			if _, err := worker.Dispatch(ctx); err != nil {
				t.Fatalf("second dispatch: %v", err)
			}
			mu.Lock()
			if posts.Load() != 1 || len(keys) != 1 || keys[0] != deliveryID {
				t.Errorf("second dispatch: posts=%d keys=%v, want one POST keyed %s", posts.Load(), keys, deliveryID)
			}
			mu.Unlock()
			if got, err := worker.Delivery(ctx, deliveryID); err != nil || got.Status != "uncertain" {
				t.Fatalf("uncertain status did not persist: %+v %v", got, err)
			}
			if total := trTotal(t, p, "uncertain"); total != 1 {
				t.Fatalf("uncertain counter=%d, want 1", total)
			}
			if total := trTotal(t, p, "failed"); total != 0 {
				t.Fatalf("failed counter=%d, want 0", total)
			}
			if tc.seeded {
				// Replaying the stale pre-dispatch snapshot must be rejected.
				stale := settleOutcome{status: "uncertain", last: &now, next: now, attempts: before.Attempts + 1}
				if err := trSettle(ctx, p, before, stale, now); !errors.Is(err, ErrStaleSettlement) {
					t.Fatalf("second settlement of a stale snapshot: %v, want ErrStaleSettlement", err)
				}
			}
		})
	}
}
