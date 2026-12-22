package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/apitoken"
)

type accessTokenTestStore struct {
	mu          sync.Mutex
	items       []apitoken.Token
	createToken apitoken.Token
	raw         string
	total       int
	createErr   error
	listErr     error
	revokeErr   error
	listedPage  int
	listedSize  int
	listCalls   int
	ownerID     string
	name        string
	scope       apitoken.Scope
}

func (*accessTokenTestStore) Authenticate(context.Context, string) (apitoken.Principal, error) {
	return apitoken.Principal{}, apitoken.ErrInvalidToken
}
func (s *accessTokenTestStore) Create(_ context.Context, owner string, input apitoken.CreateInput) (apitoken.Token, string, error) {
	s.ownerID, s.name, s.scope = owner, input.Name, input.Scope
	return s.createToken, s.raw, s.createErr
}
func (s *accessTokenTestStore) List(_ context.Context, owner string, page, size int) ([]apitoken.Token, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ownerID, s.listedPage, s.listedSize = owner, page, size
	s.listCalls++
	return s.items, s.total, s.listErr
}
func (s *accessTokenTestStore) Revoke(_ context.Context, owner, id string) error {
	s.ownerID, s.name = owner, id
	return s.revokeErr
}

func TestAccessTokenHTTPCreateListsAndRevokes(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	store := &accessTokenTestStore{raw: "st_at_one-time", createToken: apitoken.Token{ID: "123e4567-e89b-12d3-a456-426614174000", Name: "automation", Scope: apitoken.ReadWrite, CreatedAt: now}}
	handler := newAccessTokenHandler(store, &serverAuth{})
	request := withTestOwner(http.MethodPost, "/api/access-tokens", `{"name":"automation","scope":"read-write"}`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || response.Header().Get("Location") != "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000" || !strings.Contains(response.Body.String(), store.raw) {
		t.Fatalf("create response status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	var created struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil || created.Data["id"] == nil || created.Data["token"] == nil || created.Data["accessToken"] != nil {
		t.Fatalf("create response data does not match the documented flat token shape: %v", err)
	}
	if store.ownerID != "owner-id" || store.name != "automation" || store.scope != apitoken.ReadWrite {
		t.Fatalf("create arguments owner=%q name=%q scope=%q", store.ownerID, store.name, store.scope)
	}
	store.items, store.total = []apitoken.Token{store.createToken}, 1
	list := withTestOwner(http.MethodGet, "/api/access-tokens?page=2&size=3", "")
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, list)
	if listResponse.Code != http.StatusOK || strings.Contains(listResponse.Body.String(), store.raw) || store.listedPage != 2 || store.listedSize != 3 {
		t.Fatalf("list response status=%d page=%d size=%d", listResponse.Code, store.listedPage, store.listedSize)
	}
	revoke := withTestOwner(http.MethodDelete, "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000", "")
	revokeResponse := httptest.NewRecorder()
	handler.ServeHTTP(revokeResponse, revoke)
	if revokeResponse.Code != http.StatusNoContent || store.name != "123e4567-e89b-12d3-a456-426614174000" {
		t.Fatalf("revoke response status=%d id=%q", revokeResponse.Code, store.name)
	}
}

func TestAccessTokenHTTPValidationAndSafeFailures(t *testing.T) {
	store := &accessTokenTestStore{raw: "st_at_never-returned"}
	handler := newAccessTokenHandler(store, &serverAuth{})
	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"malformed", `{`, http.StatusBadRequest},
		{"unknown field", `{"name":"x","scope":"read","secret":"secret-value"}`, http.StatusBadRequest},
		{"trailing JSON", `{"name":"x","scope":"read"}{}`, http.StatusBadRequest},
		{"invalid input", `{"name":"x","scope":"admin"}`, http.StatusUnprocessableEntity},
		{"oversized", `{"name":"` + strings.Repeat("x", maxOwnerBody) + `","scope":"read"}`, http.StatusRequestEntityTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, withTestOwner(http.MethodPost, "/api/access-tokens", test.body))
			if response.Code != test.status || strings.Contains(response.Body.String(), "secret-value") {
				t.Fatalf("response status=%d body length=%d", response.Code, response.Body.Len())
			}
		})
	}
	store.createErr = errors.New("database detail")
	failedCreate := httptest.NewRecorder()
	handler.ServeHTTP(failedCreate, withTestOwner(http.MethodPost, "/api/access-tokens", `{"name":"x","scope":"read"}`))
	if failedCreate.Code != http.StatusInternalServerError || strings.Contains(failedCreate.Body.String(), "database detail") || strings.Contains(failedCreate.Body.String(), store.raw) {
		t.Fatalf("create error response status=%d", failedCreate.Code)
	}
	store.listErr = errors.New("database detail")
	failedList := httptest.NewRecorder()
	handler.ServeHTTP(failedList, withTestOwner(http.MethodGet, "/api/access-tokens", ""))
	if failedList.Code != http.StatusInternalServerError || strings.Contains(failedList.Body.String(), "database detail") {
		t.Fatalf("list error response status=%d", failedList.Code)
	}
	store.revokeErr = errors.New("database detail")
	failedRevoke := httptest.NewRecorder()
	handler.ServeHTTP(failedRevoke, withTestOwner(http.MethodDelete, "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000", ""))
	if failedRevoke.Code != http.StatusInternalServerError || strings.Contains(failedRevoke.Body.String(), "database detail") {
		t.Fatalf("revoke error response status=%d", failedRevoke.Code)
	}
}

func TestAC4_HandlerRefusalMatchesUnauthorized(t *testing.T) {
	store := &accessTokenTestStore{createErr: apitoken.ErrUnauthorized}
	refused := httptest.NewRecorder()
	newAccessTokenHandler(store, &serverAuth{}).ServeHTTP(refused, withTestOwner(http.MethodPost, "/api/access-tokens", `{"name":"held","scope":"read"}`))
	ordinary := httptest.NewRecorder()
	writeUnauthorized(ordinary, httptest.NewRequest(http.MethodPost, "/api/access-tokens", nil))
	if refused.Code != ordinary.Code || refused.Header().Get("WWW-Authenticate") != ordinary.Header().Get("WWW-Authenticate") {
		t.Fatalf("status=%d authenticate=%q", refused.Code, refused.Header().Get("WWW-Authenticate"))
	}
	if strings.Contains(strings.ToLower(refused.Body.String()), "reset") {
		t.Fatalf("refusal names a reset: %s", refused.Body.String())
	}
	assertSameProblem(t, ordinary.Body.Bytes(), refused.Body.Bytes())
}

func TestAccessTokenHTTPStoreInvalidInputMatchesEarlyValidation(t *testing.T) {
	store := &accessTokenTestStore{raw: "st_at_never-issued", createToken: apitoken.Token{ID: "123e4567-e89b-12d3-a456-426614174000"}, createErr: apitoken.ErrInvalidInput}
	handler := newAccessTokenHandler(store, &serverAuth{})
	early := httptest.NewRecorder()
	handler.ServeHTTP(early, withTestOwner(http.MethodPost, "/api/access-tokens", `{"name":"x","scope":"admin"}`))
	if store.ownerID != "" {
		t.Fatalf("early validation reached the store")
	}
	late := httptest.NewRecorder()
	handler.ServeHTTP(late, withTestOwner(http.MethodPost, "/api/access-tokens", `{"name":"held","scope":"read"}`))
	if store.name != "held" {
		t.Fatalf("valid request did not reach the store")
	}
	if late.Code != http.StatusUnprocessableEntity || early.Code != late.Code || early.Header().Get("Content-Type") != late.Header().Get("Content-Type") {
		t.Fatalf("status early=%d late=%d", early.Code, late.Code)
	}
	if late.Header().Get("Location") != "" || strings.Contains(late.Body.String(), store.raw) || strings.Contains(late.Body.String(), "123e4567-e89b-12d3-a456-426614174000") {
		t.Fatalf("invalid input issued a token: location=%q", late.Header().Get("Location"))
	}
	assertSameProblem(t, early.Body.Bytes(), late.Body.Bytes())
}

func assertSameProblem(t *testing.T, ordinary, refused []byte) {
	t.Helper()
	left, right := problemFrom(t, ordinary), problemFrom(t, refused)
	if left.Type != right.Type || left.Title != right.Title || left.Status != right.Status || left.Detail != right.Detail || len(left.Errors) != 0 || len(right.Errors) != 0 {
		t.Fatalf("problem ordinary=%+v refused=%+v", left, right)
	}
}

func problemFrom(t *testing.T, body []byte) problemResponse {
	t.Helper()
	var problem problemResponse
	if err := json.Unmarshal(body, &problem); err != nil {
		t.Fatal(err)
	}
	return problem
}

func TestAccessTokenHTTPRejectsBearerManagementAndInvalidIDs(t *testing.T) {
	store := &accessTokenTestStore{}
	handler := newAccessTokenHandler(store, &serverAuth{})
	request := httptest.NewRequest(http.MethodGet, "/api/access-tokens", nil)
	request.Header.Set("Authorization", "Bearer any-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("bearer token management status=%d", response.Code)
	}
	for _, path := range []string{"/api/access-tokens/not-a-uuid", "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000/extra"} {
		revoke := withTestOwner(http.MethodDelete, path, "")
		revokeResponse := httptest.NewRecorder()
		handler.ServeHTTP(revokeResponse, revoke)
		if revokeResponse.Code != http.StatusNotFound {
			t.Errorf("DELETE %s status=%d, want 404", path, revokeResponse.Code)
		}
	}
	wrongMethod := withTestOwner(http.MethodPut, "/api/access-tokens", "")
	methodResponse := httptest.NewRecorder()
	handler.ServeHTTP(methodResponse, wrongMethod)
	if methodResponse.Code != http.StatusMethodNotAllowed || methodResponse.Header().Get("Allow") != "GET, POST" {
		t.Fatalf("wrong method status=%d Allow=%q", methodResponse.Code, methodResponse.Header().Get("Allow"))
	}
}

func TestAccessTokenRouteMethodsMatchCollectionAndResourcePaths(t *testing.T) {
	store := &accessTokenTestStore{}
	handler := newAccessTokenHandler(store, &serverAuth{})
	for _, test := range []struct {
		method, path, allow string
	}{
		{http.MethodGet, "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000", http.MethodDelete},
		{http.MethodPost, "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000", http.MethodDelete},
		{http.MethodDelete, "/api/access-tokens", "GET, POST"},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, withTestOwner(test.method, test.path, `{"name":"must-not-create","scope":"read"}`))
		if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") != test.allow {
			t.Errorf("%s %s = %d Allow=%q, want 405 Allow=%q", test.method, test.path, response.Code, response.Header().Get("Allow"), test.allow)
		}
	}
	if store.listCalls != 0 || store.name != "" {
		t.Fatalf("wrong-route request reached store: list calls=%d name=%q", store.listCalls, store.name)
	}
	badPath := httptest.NewRecorder()
	handler.ServeHTTP(badPath, withTestOwner(http.MethodDelete, "/api/access-tokens/id/extra", ""))
	if badPath.Code != http.StatusNotFound {
		t.Fatalf("malformed token path status=%d, want 404", badPath.Code)
	}
}

func TestAccessTokenOwnerListRateLimiterIsSharedAcrossRequests(t *testing.T) {
	store := &accessTokenTestStore{}
	handler := newAccessTokenHandlerWithLimiter(store, &serverAuth{}, newNodeRateLimiter(1, 1))
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, withTestOwner(http.MethodGet, "/api/access-tokens", ""))
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, withTestOwner(http.MethodGet, "/api/access-tokens", ""))
	if first.Code != http.StatusOK || second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" || store.listCalls != 1 {
		t.Fatalf("shared limiter statuses=(%d,%d), calls=%d retry=%q", first.Code, second.Code, store.listCalls, second.Header().Get("Retry-After"))
	}
	concurrentStore := &accessTokenTestStore{}
	concurrentHandler := newAccessTokenHandlerWithLimiter(concurrentStore, &serverAuth{}, newNodeRateLimiter(1, 1))
	statuses := make(chan int, 20)
	var workers sync.WaitGroup
	for range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			response := httptest.NewRecorder()
			concurrentHandler.ServeHTTP(response, withTestOwner(http.MethodGet, "/api/access-tokens", ""))
			statuses <- response.Code
		}()
	}
	workers.Wait()
	close(statuses)
	allowed, limited := 0, 0
	for status := range statuses {
		switch status {
		case http.StatusOK:
			allowed++
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Errorf("concurrent list status = %d", status)
		}
	}
	if allowed != 1 || limited != 19 || concurrentStore.listCalls != 1 {
		t.Fatalf("concurrent limiter allowed=%d limited=%d list calls=%d", allowed, limited, concurrentStore.listCalls)
	}
}

func TestAccessTokenHTTPRejectsMissingOwnerAndUnknownToken(t *testing.T) {
	store := &accessTokenTestStore{revokeErr: apitoken.ErrNotFound}
	handler := newAccessTokenHandler(store, &serverAuth{})
	for name, call := range map[string]func(http.ResponseWriter, *http.Request){
		"list":   (&accessTokens{store: store}).list,
		"create": (&accessTokens{store: store}).create,
		"revoke": (&accessTokens{store: store}).revoke,
	} {
		response := httptest.NewRecorder()
		call(response, httptest.NewRequest(http.MethodGet, "/api/access-tokens", nil))
		if response.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated direct %s status = %d", name, response.Code)
		}
	}
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/access-tokens", nil),
		httptest.NewRequest(http.MethodPost, "/api/access-tokens", strings.NewReader(`{"name":"x","scope":"read"}`)),
		httptest.NewRequest(http.MethodDelete, "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000", nil),
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("unauthenticated %s status = %d", request.Method, response.Code)
		}
	}
	invalidPage := httptest.NewRecorder()
	handler.ServeHTTP(invalidPage, withTestOwner(http.MethodGet, "/api/access-tokens?page=0", ""))
	if invalidPage.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid token page status = %d", invalidPage.Code)
	}
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, withTestOwner(http.MethodDelete, "/api/access-tokens/123e4567-e89b-12d3-a456-426614174000", ""))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing token revoke status = %d", missing.Code)
	}
}

func withTestOwner(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	principal := apitoken.Principal{TokenID: "test-token", UserID: "owner-id", Email: "owner@example.test", Scope: apitoken.Full}
	return request.WithContext(apitoken.WithPrincipal(request.Context(), principal))
}
