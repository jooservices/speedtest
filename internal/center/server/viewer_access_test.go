package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/apicontract"
	"github.com/jooservices/speedtest/internal/center/apitoken"
	"github.com/jooservices/speedtest/internal/center/audit"
	"github.com/jooservices/speedtest/internal/center/auth"
)

// roleTestAuth answers three sessions: an owner, a viewer and an account whose role is missing.
type roleTestAuth struct{ scriptedAuthService }

func (roleTestAuth) Session(_ context.Context, token string) (auth.SessionView, error) {
	identities := map[string]*auth.Identity{
		"owner-session":    {ID: "owner-id", Email: "owner@example.test", Role: auth.RoleOwner},
		"viewer-session":   {ID: "viewer-id", Email: "viewer@example.test", Role: auth.RoleViewer},
		"roleless-session": {ID: "roleless-id", Email: "roleless@example.test"},
	}
	switch token {
	case "broken-session":
		return auth.SessionView{}, errors.New("session store down")
	case "anonymous-session":
		return auth.SessionView{Token: token, CSRFToken: "csrf-value", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	identity, ok := identities[token]
	if !ok {
		return auth.SessionView{}, auth.ErrInvalidSession
	}
	return auth.SessionView{Token: token, Identity: identity, CSRFToken: "csrf-value", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func sessionWrite(cookie string) func(*http.Request) {
	return func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "speedtest_session", Value: cookie})
		r.Header.Set("Origin", "http://center.test")
		r.Header.Set("X-CSRF-Token", "csrf-value")
	}
}

func sessionRead(cookie string) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "speedtest_session", Value: cookie}) }
}

// roleProbe records whether a handler behind a gate was reached and with which role.
func roleProbe() (http.Handler, *string) {
	role := ""
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role, _ = r.Context().Value(ownerRoleContextKey{}).(string)
		w.WriteHeader(http.StatusNoContent)
	}), &role
}

func TestRequireOwnerRefusesEveryRoleButTheOwner(t *testing.T) {
	for _, test := range []struct {
		cookie   string
		want     int
		wantRole string
	}{
		{"owner-session", http.StatusNoContent, auth.RoleOwner},
		{"viewer-session", http.StatusForbidden, ""},
		{"roleless-session", http.StatusForbidden, ""},
		{"unknown-session", http.StatusUnauthorized, ""},
	} {
		probe, role := roleProbe()
		handler := (&serverAuth{service: roleTestAuth{}}).requireOwner(probe)
		request := httptest.NewRequest(http.MethodPost, "http://center.test/api/nodes", nil)
		sessionWrite(test.cookie)(request)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.want || *role != test.wantRole {
			t.Errorf("%s: status=%d role=%q, want %d role=%q", test.cookie, response.Code, *role, test.want, test.wantRole)
		}
		if test.want == http.StatusForbidden && !strings.Contains(response.Body.String(), "Read-only account") {
			t.Errorf("%s: the refusal does not say the account is read-only: %s", test.cookie, response.Body.String())
		}
	}
}

func TestRequireOwnerLetsAnAccessTokenThrough(t *testing.T) {
	probe, role := roleProbe()
	request := httptest.NewRequest(http.MethodPost, "http://center.test/api/nodes", nil)
	request = request.WithContext(apitoken.WithPrincipal(request.Context(), apitoken.Principal{TokenID: "t", UserID: "owner-id", Email: "owner@example.test", Scope: apitoken.Full}))
	response := httptest.NewRecorder()
	(&serverAuth{service: roleTestAuth{}}).requireOwner(probe).ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || *role != auth.RoleOwner {
		t.Fatalf("a token request: status=%d role=%q, want 204 and owner", response.Code, *role)
	}
}

func TestSessionGatesSeparateReadsOpenToViewersFromOwnerOnlyReads(t *testing.T) {
	for _, test := range []struct {
		name       string
		gate       func(*serverAuth, http.Handler) http.Handler
		cookie     string
		want       int
		wantViewer bool
	}{
		{"open read, owner", (*serverAuth).requireSession, "owner-session", http.StatusNoContent, false},
		{"open read, viewer", (*serverAuth).requireSession, "viewer-session", http.StatusNoContent, true},
		{"owner-only read, owner", (*serverAuth).requireOwnerSession, "owner-session", http.StatusNoContent, false},
		{"owner-only read, viewer", (*serverAuth).requireOwnerSession, "viewer-session", http.StatusForbidden, false},
		{"owner-only read, no role", (*serverAuth).requireOwnerSession, "roleless-session", http.StatusForbidden, false},
	} {
		probe, role := roleProbe()
		request := httptest.NewRequest(http.MethodGet, "http://center.test/api/nodes", nil)
		sessionRead(test.cookie)(request)
		response := httptest.NewRecorder()
		test.gate(&serverAuth{service: roleTestAuth{}}, probe).ServeHTTP(response, request)
		if response.Code != test.want || (test.wantViewer && *role != auth.RoleViewer) {
			t.Errorf("%s: status=%d role=%q, want %d", test.name, response.Code, *role, test.want)
		}
	}
	probe, role := roleProbe()
	request := httptest.NewRequest(http.MethodGet, "http://center.test/api/nodes", nil)
	request = request.WithContext(apitoken.WithPrincipal(request.Context(), apitoken.Principal{TokenID: "t", UserID: "owner-id", Scope: apitoken.ReadOnly}))
	response := httptest.NewRecorder()
	(&serverAuth{service: roleTestAuth{}}).requireOwnerSession(probe).ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || *role != auth.RoleOwner {
		t.Errorf("an owner-only read with a token: status=%d role=%q, want 204 and owner", response.Code, *role)
	}
}

// ownerOnlyReads are the read operations that a viewer must not use because they reveal accounts, tokens, installs or the
// audit log. A new read route that does the same must be added here, or a viewer can use it.
var ownerOnlyReads = []string{
	"GET /api/viewers", "GET /api/access-tokens", "GET /api/audit",
	"GET /api/installations/{id}", "GET /api/installations/{id}/events",
	"GET /api/nodes/creation-receipt",
}

// accountOperations change only the signed-in account itself (sign-in, sign-out, password, two-factor), so a viewer may call
// them; the agent API is authenticated by a node credential, not by a session.
func accountOrAgentOperation(path string) bool {
	return strings.HasPrefix(path, "/api/auth/") || strings.HasPrefix(path, "/api/agent/")
}

func viewerOptions(records *fakeAudit) Options {
	options := configuredOptions()
	options.Auth = roleTestAuth{}
	options.Audit = records
	return options
}

func readOnlyRefusal(t *testing.T, key string, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "Read-only account") {
		t.Errorf("%s as a viewer: status=%d body=%s, want 403 read-only", key, response.Code, response.Body.String())
	}
}

// checkViewerOperation sends one operation of the contract as a viewer and checks the answer for its kind: a write or an
// owner-only read is refused, any other read is open. It reports whether the operation was a write.
func checkViewerOperation(t *testing.T, handler http.Handler, operation apicontract.Operation, ownerOnly map[string]bool) bool {
	t.Helper()
	key := operation.Method + " " + operation.Path
	path := concretePath(operation.Path)
	switch {
	case operation.Method != http.MethodGet:
		readOnlyRefusal(t, key, do(handler, operation.Method, path, `{}`, sessionWrite("viewer-session")))
		return true
	case ownerOnly[key]:
		readOnlyRefusal(t, key, do(handler, operation.Method, path, "", sessionRead("viewer-session")))
	default:
		if response := do(handler, operation.Method, path, "", sessionRead("viewer-session")); response.Code == http.StatusForbidden || response.Code == http.StatusUnauthorized {
			t.Errorf("%s as a viewer: status=%d, a viewer must be able to read it", key, response.Code)
		}
	}
	return false
}

// rejectedWritesOf counts the refused writes of one actor in the audit log.
func rejectedWritesOf(records *fakeAudit, actor string) int {
	count := 0
	for _, entry := range records.entries {
		if entry.Action == audit.ActionRejected && entry.Actor == actor {
			count++
		}
	}
	return count
}

func TestAViewerSessionReadsButNeverWritesOrReachesASecret(t *testing.T) {
	operations, err := apicontract.Operations()
	if err != nil {
		t.Fatal(err)
	}
	records := &fakeAudit{}
	handler := newNodeHandler(viewerOptions(records))
	ownerOnly := map[string]bool{}
	for _, key := range ownerOnlyReads {
		ownerOnly[key] = true
	}
	writes := 0
	for _, operation := range operations {
		if !strings.HasPrefix(operation.Path, "/api/") || accountOrAgentOperation(operation.Path) {
			continue
		}
		if checkViewerOperation(t, handler, operation, ownerOnly) {
			writes++
		}
		delete(ownerOnly, operation.Method+" "+operation.Path)
	}
	for key := range ownerOnly {
		t.Errorf("%s is listed as an owner-only read but is not an operation of docs/openapi.yaml", key)
	}
	if writes < 30 {
		t.Fatalf("only %d write operations were checked, the contract has many more", writes)
	}
	if rejected := rejectedWritesOf(records, "viewer@example.test"); rejected != writes {
		t.Fatalf("%d rejected writes are in the audit log for the viewer, want %d (one per write)", rejected, writes)
	}
}

func TestTheOwnerStillWritesAndReadsEverythingAViewerCannot(t *testing.T) {
	handler := newNodeHandler(viewerOptions(&fakeAudit{}))
	for _, key := range ownerOnlyReads {
		parts := strings.SplitN(key, " ", 2)
		response := do(handler, parts[0], concretePath(parts[1]), "", sessionRead("owner-session"))
		if response.Code == http.StatusForbidden || response.Code == http.StatusUnauthorized {
			t.Errorf("%s as the owner: status=%d", key, response.Code)
		}
	}
	response := do(handler, http.MethodPost, "/api/nodes", `{"name":"edge","expectedDown":300,"expectedUp":100}`, sessionWrite("owner-session"))
	if response.Code == http.StatusForbidden || response.Code == http.StatusUnauthorized {
		t.Errorf("creating a node as the owner: status=%d", response.Code)
	}
}

func TestAViewerMayChangeItsOwnPassword(t *testing.T) {
	changed := ""
	service := roleTestAuth{scriptedAuthService{password: func(_ context.Context, token, current, next, _ string) (auth.SessionView, error) {
		changed = token
		return auth.SessionView{Token: "new-token", Identity: &auth.Identity{ID: "viewer-id", Email: "viewer@example.test", Role: auth.RoleViewer}, CSRFToken: "csrf-value", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}}
	options := viewerOptions(&fakeAudit{})
	options.Auth = service
	response := do(newNodeHandler(options), http.MethodPost, "/api/auth/password", `{"currentPassword":"old password 1","newPassword":"new password 12"}`, sessionWrite("viewer-session"))
	if response.Code != http.StatusNoContent || changed != "viewer-session" {
		t.Fatalf("a viewer changing its own password: status=%d token=%q body=%s", response.Code, changed, response.Body.String())
	}
}

func TestSessionGatesRefuseMissingInvalidAndBrokenSessions(t *testing.T) {
	for name, gate := range map[string]func(*serverAuth, http.Handler) http.Handler{
		"open read": (*serverAuth).requireSession, "owner-only read": (*serverAuth).requireOwnerSession,
	} {
		for _, test := range []struct {
			cookie string
			want   int
		}{{"", http.StatusUnauthorized}, {"unknown-session", http.StatusUnauthorized}, {"anonymous-session", http.StatusUnauthorized}, {"broken-session", http.StatusInternalServerError}} {
			probe, _ := roleProbe()
			request := httptest.NewRequest(http.MethodGet, "http://center.test/api/nodes", nil)
			if test.cookie != "" {
				sessionRead(test.cookie)(request)
			}
			response := httptest.NewRecorder()
			gate(&serverAuth{service: roleTestAuth{}}, probe).ServeHTTP(response, request)
			if response.Code != test.want {
				t.Errorf("%s with cookie %q: status=%d, want %d", name, test.cookie, response.Code, test.want)
			}
		}
		probe, _ := roleProbe()
		response := httptest.NewRecorder()
		gate(&serverAuth{}, probe).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://center.test/api/nodes", nil))
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without an authentication service: status=%d, want 503", name, response.Code)
		}
		response = httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "http://center.test/api/nodes", nil)
		sessionRead("owner-session")(request)
		gate(&serverAuth{service: roleTestAuth{}, requireHTTPS: true}, probe).ServeHTTP(response, request)
		if response.Code != http.StatusForbidden {
			t.Errorf("%s over plain HTTP where HTTPS is required: status=%d, want 403", name, response.Code)
		}
	}
}

func TestARefusedViewerWriteStaysRefusedWhenTheAuditLogFailsOrIsMissing(t *testing.T) {
	var logged bytes.Buffer
	failing := viewerOptions(&fakeAudit{failAdd: true})
	failing.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	response := do(newNodeHandler(failing), http.MethodPost, "/api/nodes", `{}`, sessionWrite("viewer-session"))
	if response.Code != http.StatusForbidden || !strings.Contains(logged.String(), "audit entry not recorded") {
		t.Fatalf("a failing audit log: status=%d, log=%q", response.Code, logged.String())
	}
	noStore := viewerOptions(nil)
	noStore.Audit = nil
	noStore.NotificationEvents = &fakeNotificationEvents{}
	if response := do(newNodeHandler(noStore), http.MethodPost, "/api/nodes", `{}`, sessionWrite("viewer-session")); response.Code != http.StatusForbidden {
		t.Fatalf("no audit store: status=%d, want 403", response.Code)
	}
}
