package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/auth"
)

const viewerTestID = "123e4567-e89b-12d3-a456-426614174000"

type fakeViewerAccounts struct {
	items      []auth.Viewer
	total      int
	createErr  error
	listErr    error
	removeErr  error
	createdFor [2]string
	listedPage int
	listedSize int
	removedID  string
}

func (f *fakeViewerAccounts) Create(_ context.Context, email, password string) (auth.Viewer, error) {
	f.createdFor = [2]string{email, password}
	return auth.Viewer{ID: viewerTestID, Email: email, CreatedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}, f.createErr
}

func (f *fakeViewerAccounts) List(_ context.Context, page, size int) ([]auth.Viewer, int, error) {
	f.listedPage, f.listedSize = page, size
	return f.items, f.total, f.listErr
}

func (f *fakeViewerAccounts) Remove(_ context.Context, id string) error {
	f.removedID = id
	return f.removeErr
}

func serveViewer(handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, withTestOwner(method, path, body))
	return response
}

func TestViewerHTTPCreatesAViewer(t *testing.T) {
	accounts := &fakeViewerAccounts{}
	created := serveViewer(newViewerHandler(accounts, &serverAuth{}), http.MethodPost, "/api/viewers", `{"email":"family@example.test","password":"a long enough password"}`)
	if created.Code != http.StatusCreated || created.Header().Get("Location") != "/api/viewers/"+viewerTestID {
		t.Fatalf("create status=%d location=%q", created.Code, created.Header().Get("Location"))
	}
	if accounts.createdFor != [2]string{"family@example.test", "a long enough password"} {
		t.Fatalf("create arguments = %v", accounts.createdFor)
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &body); err != nil || body.Data["id"] != viewerTestID || body.Data["email"] != "family@example.test" || body.Data["createdAt"] == nil {
		t.Fatalf("create body = %s (%v)", created.Body.String(), err)
	}
	if strings.Contains(created.Body.String(), "password") {
		t.Fatalf("the create response mentions a password: %s", created.Body.String())
	}
}

func TestViewerHTTPListsAPage(t *testing.T) {
	accounts := &fakeViewerAccounts{items: []auth.Viewer{{ID: viewerTestID, Email: "family@example.test"}}, total: 1}
	listed := serveViewer(newViewerHandler(accounts, &serverAuth{}), http.MethodGet, "/api/viewers?page=2&size=3", "")
	if listed.Code != http.StatusOK || accounts.listedPage != 2 || accounts.listedSize != 3 || !strings.Contains(listed.Body.String(), "family@example.test") {
		t.Fatalf("list status=%d page=%d size=%d body=%s", listed.Code, accounts.listedPage, accounts.listedSize, listed.Body.String())
	}
}

func TestViewerHTTPRemovesAViewer(t *testing.T) {
	accounts := &fakeViewerAccounts{}
	removed := serveViewer(newViewerHandler(accounts, &serverAuth{}), http.MethodDelete, "/api/viewers/"+viewerTestID, "")
	if removed.Code != http.StatusNoContent || accounts.removedID != viewerTestID {
		t.Fatalf("remove status=%d id=%q", removed.Code, accounts.removedID)
	}
}

func TestViewerHTTPMapsEveryOutcomeToItsStatus(t *testing.T) {
	const good = `{"email":"family@example.test","password":"a long enough password"}`
	for _, test := range []struct {
		name, body string
		err        error
		status     int
	}{
		{"malformed", `{`, nil, http.StatusBadRequest},
		{"unknown field", `{"email":"a@example.test","password":"x","role":"owner"}`, nil, http.StatusBadRequest},
		{"trailing JSON", good + `{}`, nil, http.StatusBadRequest},
		{"oversized", `{"email":"` + strings.Repeat("x", maxOwnerBody) + `","password":"x"}`, nil, http.StatusRequestEntityTooLarge},
		{"invalid e-mail", good, auth.ErrInvalidEmail, http.StatusUnprocessableEntity},
		{"weak password", good, auth.ErrPasswordPolicy, http.StatusUnprocessableEntity},
		{"e-mail already used", good, auth.ErrEmailTaken, http.StatusConflict},
		{"store failure", good, errors.New("database detail"), http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := newViewerHandler(&fakeViewerAccounts{createErr: test.err}, &serverAuth{})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, withTestOwner(http.MethodPost, "/api/viewers", test.body))
			if response.Code != test.status || strings.Contains(response.Body.String(), "database detail") {
				t.Fatalf("status=%d, want %d; body=%s", response.Code, test.status, response.Body.String())
			}
		})
	}

	failing := &fakeViewerAccounts{listErr: errors.New("database detail"), removeErr: errors.New("database detail")}
	handler := newViewerHandler(failing, &serverAuth{})
	for _, request := range []*http.Request{
		withTestOwner(http.MethodGet, "/api/viewers", ""),
		withTestOwner(http.MethodDelete, "/api/viewers/"+viewerTestID, ""),
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "database detail") {
			t.Errorf("%s %s status=%d body=%s", request.Method, request.URL.Path, response.Code, response.Body.String())
		}
	}
	failing.removeErr = auth.ErrNotFound
	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, withTestOwner(http.MethodDelete, "/api/viewers/"+viewerTestID, ""))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("removing a viewer that does not exist status=%d, want 404", missing.Code)
	}
	invalidPage := httptest.NewRecorder()
	handler.ServeHTTP(invalidPage, withTestOwner(http.MethodGet, "/api/viewers?page=0", ""))
	if invalidPage.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an invalid page status=%d, want 422", invalidPage.Code)
	}
}

func TestViewerHTTPRefusesTokensBadPathsAndMethods(t *testing.T) {
	handler := newViewerHandler(&fakeViewerAccounts{}, &serverAuth{})
	bearer := httptest.NewRequest(http.MethodGet, "/api/viewers", nil)
	bearer.Header.Set("Authorization", "Bearer any-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, bearer)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("a bearer token managing viewers status=%d, want 401", response.Code)
	}
	for _, path := range []string{"/api/viewers/", "/api/viewers/not-a-uuid", "/api/viewers/" + viewerTestID + "/extra"} {
		missing := httptest.NewRecorder()
		handler.ServeHTTP(missing, withTestOwner(http.MethodDelete, path, ""))
		if missing.Code != http.StatusNotFound {
			t.Errorf("DELETE %s status=%d, want 404", path, missing.Code)
		}
	}
	for _, test := range []struct{ method, path, allow string }{
		{http.MethodPut, "/api/viewers", "GET, POST"},
		{http.MethodGet, "/api/viewers/" + viewerTestID, http.MethodDelete},
	} {
		wrong := httptest.NewRecorder()
		handler.ServeHTTP(wrong, withTestOwner(test.method, test.path, ""))
		if wrong.Code != http.StatusMethodNotAllowed || wrong.Header().Get("Allow") != test.allow {
			t.Errorf("%s %s status=%d Allow=%q, want 405 %q", test.method, test.path, wrong.Code, wrong.Header().Get("Allow"), test.allow)
		}
	}
}

func TestViewerRouteMatchesOnlyTheViewerPaths(t *testing.T) {
	for path, want := range map[string]bool{"/api/viewers": true, "/api/viewers/x": true, "/api/viewer": false, "/api/viewersx": false, "/api/nodes": false} {
		if got := viewerRoute(path); got != want {
			t.Errorf("viewerRoute(%q) = %v, want %v", path, got, want)
		}
	}
}
