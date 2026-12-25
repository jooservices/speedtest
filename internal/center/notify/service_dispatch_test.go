package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAC4DirectTelegramTransportWithoutServiceConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/botlegacy-token/sendMessage" {
			t.Errorf("direct Bot API request: %s %s", r.Method, r.URL.Path)
		}
		var payload struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if payload.ChatID != "legacy-chat" || payload.Text != "alert" {
			t.Errorf("direct Bot API payload: %+v", payload)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()
	transport := &Transport{TelegramURL: server.URL, Client: server.Client()}
	if err := transport.Send(context.Background(), "telegram", "legacy-chat", "legacy-token", "alert"); err != nil {
		t.Fatal(err)
	}
}

func TestServicePlainTextKeepsEscapedVariablesAndRemovesTemplateMarkup(t *testing.T) {
	got := servicePlainText("⚠️ <b>Speed low</b>\nRouter &lt;east&gt; &amp; west")
	want := "⚠️ Speed low\nRouter <east> & west"
	if got != want {
		t.Fatalf("plain service text=%q, want %q", got, want)
	}
}

func TestServicePlainTextPreservesTemplateLinks(t *testing.T) {
	got := servicePlainText(`<b>Alert</b> <a href="https://dashboard.example/a?x=1&amp;y=2">Open dashboard</a> and <a href="https://dashboard.example/raw">https://dashboard.example/raw</a>`)
	want := "Alert Open dashboard (https://dashboard.example/a?x=1&y=2) and https://dashboard.example/raw"
	if got != want {
		t.Fatalf("plain service links=%q, want %q", got, want)
	}
}

func TestServiceSubmissionRejectionClassification(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 422} {
		if !serviceSubmissionRejected(code) {
			t.Errorf("HTTP %d is a known rejection", code)
		}
	}
	for _, code := range []int{0, 408, 409, 425, 429, 500, 503} {
		if serviceSubmissionRejected(code) {
			t.Errorf("HTTP %d may have been accepted or should retry", code)
		}
	}
}

func TestServiceTextLimitMatchesProducerAPI(t *testing.T) {
	if !validServiceText(strings.Repeat("🙂", 4096)) {
		t.Fatal("4096 Unicode characters must fit")
	}
	if validServiceText(strings.Repeat("🙂", 4097)) {
		t.Fatal("4097 Unicode characters must fail")
	}
	if validServiceText(" \n ") {
		t.Fatal("whitespace-only text must fail")
	}
}

func TestServiceRetryStopsBeforeMinimumIdempotencyRetention(t *testing.T) {
	created := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	d := Delivery{Status: "pending", CreatedAt: created, Attempts: 2}
	outcome := serviceRetry(d, created.Add(22*time.Hour+59*time.Minute), ErrSend)
	if outcome.next.After(created.Add(serviceSubmissionWindow)) {
		t.Fatalf("retry scheduled after safe key window: %s", outcome.next)
	}
}

func TestServiceExpiryUsesDurablePostMarkerRatherThanAttemptCount(t *testing.T) {
	created := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	beforePost := Delivery{Status: "pending", CreatedAt: created, Attempts: 4}
	result, expired := serviceSubmissionExpired(beforePost, created.Add(serviceSubmissionWindow))
	if !expired || result.status != "failed" {
		t.Fatalf("local preparation failures must not imply a remote POST: %+v", result)
	}
	mayHavePosted := Delivery{Status: "pending", CreatedAt: created, serviceMayHavePosted: true}
	result, expired = serviceSubmissionExpired(mayHavePosted, created.Add(serviceSubmissionWindow))
	if !expired || result.status != "uncertain" {
		t.Fatalf("possible remote POST must remain uncertain: %+v", result)
	}
}

func TestServiceReceiptStatesDoNotConfuseAcceptanceWithDelivery(t *testing.T) {
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ remote, local string }{
		{"accepted", "submitted"}, {"processing", "submitted"}, {"delivered", "sent"},
		{"failed", "failed"}, {"uncertain", "uncertain"},
	} {
		outcome := serviceReceiptOutcome(Delivery{}, now, serviceReceipt{Status: tc.remote})
		if outcome.status != tc.local {
			t.Errorf("remote %s mapped to %s, want %s", tc.remote, outcome.status, tc.local)
		}
	}
}

type receiptTransport func(*http.Request) (*http.Response, error)

func (f receiptTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDeliveryServiceMalformedReceiptNeverConfirmsOrLeaks(t *testing.T) {
	const id = "20000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name, body string
		code       int
	}{
		{"invalid JSON", "marker", http.StatusOK},
		{"truncated", strings.Repeat(" ", 4096) + `{"id":"` + id + `","status":"delivered"}`, http.StatusOK},
		{"invalid identity", `{"id":"marker","status":"delivered"}`, http.StatusOK},
		{"unknown status", `{"id":"` + id + `","status":"marker"}`, http.StatusOK},
		{"redirect", "marker", http.StatusFound},
		{"transport failure", "marker", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := receiptTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodGet || req.URL.Host != "fixture.invalid" {
					t.Fatal("receipt poll followed redirect or resubmitted")
				}
				if tc.code == 0 {
					return nil, errors.New(tc.body)
				}
				return &http.Response{StatusCode: tc.code, Header: http.Header{"Location": {"https://other.invalid"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			httpClient := &http.Client{Transport: transport}
			s := Store{Service: &ServiceClient{URL: "https://fixture.invalid", Key: "marker", HTTP: httpClient}}
			d := Delivery{Status: "submitted", Attempts: 2, serviceReceiptID: new(id)}
			now := time.Now()
			got, err := s.pollServiceReceipt(t.Context(), d, now)
			checkReceiptRetry(t, got, err, calls, now)
			if httpClient.Timeout != 0 || httpClient.CheckRedirect != nil {
				t.Error("service client changed caller redirect or timeout settings")
			}
		})
	}
}

func checkReceiptRetry(t *testing.T, got settleOutcome, err error, calls int, now time.Time) {
	t.Helper()
	if err != nil || calls != 1 || got.status != "submitted" || got.attempts != 3 || !got.next.Equal(now.Add(Backoff(3))) {
		t.Fatalf("invalid receipt must retry polling once with backoff, err=%v calls=%d status=%s", err, calls, got.status)
	}
	if got.reason != "service_unavailable" || got.safeError == nil || strings.Contains(*got.safeError, "marker") || got.attemptErr != ErrSend {
		t.Error("receipt failure surfaced unsafe provider data")
	}
}

func TestDeliveryServiceRejectsInvalidInputsBeforeTransport(t *testing.T) {
	const id = "20000000-0000-4000-8000-000000000001"
	client := ServiceClient{URL: "https://fixture.invalid", HTTP: &http.Client{Transport: receiptTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid service input reached transport")
		return nil, ErrSend
	})}}
	check := func(got serviceReceipt, status int, err error) {
		t.Helper()
		if got != (serviceReceipt{}) || status != 0 || err != errServiceResponse {
			t.Error("invalid input must produce only a safe error")
		}
	}
	check(client.Submit(t.Context(), "marker", id, "text"))
	check(client.Submit(t.Context(), id, "marker", "text"))
	check(client.Receipt(t.Context(), "marker"))
	client.URL = "https://%marker"
	check(client.Receipt(t.Context(), id))
}

func TestDeliveryServiceLocalFailureDoesNotCountAsSend(t *testing.T) {
	store, _ := publicationFixture()
	now := store.now()
	failure := errors.New("marker")
	store.Service = &ServiceClient{URL: "https://fixture.invalid"}
	d := Delivery{Channel: "telegram", Status: "pending", CreatedAt: now, Attempts: 1, serviceText: new("text"), serviceDestinationID: new("destination")}
	for _, tc := range []struct {
		name  string
		tx    deliveryTx
		event *string
	}{
		{"quiet hours unavailable", deliveryTx{queryErr: failure}, new("event")},
		{"cannot persist send intent", deliveryTx{execErr: failure}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d.EventID = tc.event
			if _, err := store.prepareServicePayload(t.Context(), tc.tx, d, now); err != failure {
				t.Errorf("prepare err=%v", err)
			}
			if _, err := store.submitServicePayload(t.Context(), tc.tx, d, now); err != failure {
				t.Errorf("submit err=%v", err)
			}
		})
	}
	d.EventID = nil
	store.Settings = digestPreferencesFixture{err: failure}
	got, err := store.prepareServicePayload(t.Context(), deliveryTx{}, d, now)
	if err != nil || got.reason != "preparation_unavailable" || got.attempts != d.Attempts || !got.next.Equal(now.Add(time.Minute)) {
		t.Error("failed preparation must retry locally without counting an attempt")
	}
	if _, err := store.submitServicePayload(t.Context(), deliveryTx{}, d, now); err != failure {
		t.Errorf("settings error before submission=%v", err)
	}
}
