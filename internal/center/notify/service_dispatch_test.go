package notify

import (
	"context"
	"encoding/json"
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
