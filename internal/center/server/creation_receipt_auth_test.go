package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	receiptTestNodeID      = "123e4567-e89b-12d3-a456-426614174000"
	receiptTestFingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// receiptCounter records how often the creation receipt reaches the service.
type receiptCounter struct {
	*fakeNodeCredentialService
	calls int
}

func (c *receiptCounter) CreationReceipt(_ context.Context, _, _ string) (string, error) {
	c.calls++
	return receiptTestNodeID, nil
}

func withReceiptFingerprint(next func(*http.Request)) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("X-Node-Creation-Receipt", receiptTestFingerprint)
		if next != nil {
			next(r)
		}
	}
}

func fullBearer(r *http.Request) { r.Header.Set("Authorization", "Bearer valid-token") }

func TestCreationReceiptIsOwnerSessionOnlyAtTheRouter(t *testing.T) {
	service := &receiptCounter{fakeNodeCredentialService: &fakeNodeCredentialService{}}
	options := configuredOptions()
	tokens := options.AccessTokens.(*tokenAuthStore)
	options.NodeCredentials = service
	handler := NewHandler(options)

	// Positive control: this Full token is authenticated by the store exactly once on the scoped list.
	if got := do(handler, http.MethodGet, "/api/nodes", "", fullBearer); got.Code != http.StatusOK {
		t.Fatalf("Full token on the scoped node list = %d, want 200: %s", got.Code, got.Body.String())
	}
	if tokens.calls != 1 {
		t.Fatalf("token store calls after the scoped list = %d, want 1", tokens.calls)
	}

	for _, denied := range []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"anonymous", withReceiptFingerprint(nil)},
		{"full access token without a cookie", withReceiptFingerprint(fullBearer)},
	} {
		t.Run(denied.name, func(t *testing.T) {
			requireReceiptUnauthorized(t, do(handler, http.MethodGet, "/api/nodes/creation-receipt", "", denied.mutate))
		})
	}
	if tokens.calls != 1 || service.calls != 0 {
		t.Fatalf("denied receipts reached token store %d times (want 1 total) and service %d times (want 0)", tokens.calls, service.calls)
	}

	got := do(handler, http.MethodGet, "/api/nodes/creation-receipt", "", withReceiptFingerprint(sessionRead("owner-session")))
	requireOwnerReceipt(t, got)
	if service.calls != 1 || tokens.calls != 1 {
		t.Fatalf("owner receipt: service calls = %d (want 1), token store calls = %d (want 1)", service.calls, tokens.calls)
	}
}

func requireOwnerReceipt(t *testing.T, got *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), receiptTestNodeID) {
		t.Fatalf("owner session receipt = %d %s, want 200 with the node id", got.Code, got.Body.String())
	}
	if cache := got.Header().Get("Cache-Control"); cache != "no-store" {
		t.Fatalf("owner receipt Cache-Control = %q, want no-store", cache)
	}
}

func requireReceiptUnauthorized(t *testing.T, got *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401: %s", got.Code, got.Body.String())
	}
	if strings.Contains(got.Body.String(), receiptTestNodeID) {
		t.Error("response leaked the node id")
	}
}
