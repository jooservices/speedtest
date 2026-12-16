//go:build integration

package auth_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/apitoken"
	"github.com/jooservices/speedtest/internal/center/audit"
	"github.com/jooservices/speedtest/internal/center/auth"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/ownerapi"
	"github.com/jooservices/speedtest/internal/center/server"
)

type signedIn struct {
	cookie *http.Cookie
	csrf   string
}

// signIn bootstraps an anonymous session and signs in with it, as the browser does.
func signIn(t *testing.T, handler http.Handler, email, password string) signedIn {
	t.Helper()
	bootstrap := httptest.NewRecorder()
	handler.ServeHTTP(bootstrap, httptest.NewRequest(http.MethodGet, "http://speedtest.local/api/auth/me", nil))
	var anonymous struct {
		Data struct {
			CSRFToken string `json:"csrfToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bootstrap.Body.Bytes(), &anonymous); err != nil || len(bootstrap.Result().Cookies()) == 0 {
		t.Fatalf("anonymous bootstrap = %d %s", bootstrap.Code, bootstrap.Body.String())
	}
	login := httptest.NewRequest(http.MethodPost, "http://speedtest.local/api/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)))
	login.AddCookie(bootstrap.Result().Cookies()[0])
	login.Header.Set("Origin", "http://speedtest.local")
	login.Header.Set("X-CSRF-Token", anonymous.Data.CSRFToken)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, login)
	var session struct {
		Data struct {
			CSRFToken string `json:"csrfToken"`
			User      struct {
				Role string `json:"role"`
			} `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil || response.Code != http.StatusOK || len(response.Result().Cookies()) == 0 {
		t.Fatalf("login %s = %d %s", email, response.Code, response.Body.String())
	}
	return signedIn{cookie: response.Result().Cookies()[0], csrf: session.Data.CSRFToken}
}

func (s signedIn) request(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, "http://speedtest.local"+path, strings.NewReader(body))
	request.AddCookie(s.cookie)
	request.Header.Set("Origin", "http://speedtest.local")
	request.Header.Set("X-CSRF-Token", s.csrf)
	return request
}

func TestOwnerManagesViewersAndRemovalEndsTheirSessionsIntegration(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := db.Migrate(ctx, pool, "up"); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(store, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 20, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	tag := hex.EncodeToString(suffix[:])
	ownerEmail, viewerEmail := "owner-"+tag+"@example.test", "viewer-"+tag+"@example.test"
	const password = "integration password one"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SeedAdmin(ctx, ownerEmail, hash); err != nil {
		t.Fatal(err)
	}
	owner, err := store.FindUserByEmail(ctx, ownerEmail)
	if err != nil || owner.Role != auth.RoleOwner {
		t.Fatalf("the seeded user = %+v, %v; want role owner", owner.Identity, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE lower(email) IN ($1,$2)`, ownerEmail, viewerEmail)
		_, _ = pool.Exec(ctx, `DELETE FROM audit_log WHERE actor=$1`, ownerEmail)
	})
	handler := server.NewHandler(server.Options{Auth: service, Viewers: auth.NewViewerService(store), Audit: &audit.Store{DB: pool}})
	ownerSession := signIn(t, handler, ownerEmail, password)

	create := func(email string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, ownerSession.request(http.MethodPost, "/api/viewers", fmt.Sprintf(`{"email":%q,"password":%q}`, email, password)))
		return response
	}
	created := create(viewerEmail)
	var viewer struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &viewer); err != nil || created.Code != http.StatusCreated || viewer.Data.ID == "" {
		t.Fatalf("create viewer = %d %s", created.Code, created.Body.String())
	}
	if duplicate := create(strings.ToUpper(viewerEmail)); duplicate.Code != http.StatusConflict {
		t.Fatalf("the same e-mail in another case = %d, want 409", duplicate.Code)
	}
	if existing := create(ownerEmail); existing.Code != http.StatusConflict {
		t.Fatalf("the e-mail of an owner = %d, want 409", existing.Code)
	}

	listed := httptest.NewRecorder()
	handler.ServeHTTP(listed, ownerSession.request(http.MethodGet, "/api/viewers?size=100", ""))
	if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), viewerEmail) || strings.Contains(listed.Body.String(), ownerEmail) || strings.Contains(listed.Body.String(), "password") {
		t.Fatalf("list viewers = %d %s", listed.Code, listed.Body.String())
	}

	viewerSession := signIn(t, handler, viewerEmail, password)
	me := httptest.NewRecorder()
	handler.ServeHTTP(me, viewerSession.request(http.MethodGet, "/api/auth/me", ""))
	if me.Code != http.StatusOK || !strings.Contains(me.Body.String(), `"role":"viewer"`) {
		t.Fatalf("the viewer's session = %d %s; want role viewer", me.Code, me.Body.String())
	}

	removed := httptest.NewRecorder()
	handler.ServeHTTP(removed, ownerSession.request(http.MethodDelete, "/api/viewers/"+viewer.Data.ID, ""))
	if removed.Code != http.StatusNoContent {
		t.Fatalf("remove viewer = %d %s", removed.Code, removed.Body.String())
	}
	after := httptest.NewRecorder()
	handler.ServeHTTP(after, viewerSession.request(http.MethodGet, "/api/auth/me", ""))
	if after.Code != http.StatusUnauthorized {
		t.Fatalf("a removed viewer's old session = %d, want 401", after.Code)
	}
	again := httptest.NewRecorder()
	handler.ServeHTTP(again, ownerSession.request(http.MethodDelete, "/api/viewers/"+viewer.Data.ID, ""))
	if again.Code != http.StatusNotFound {
		t.Fatalf("removing the same viewer again = %d, want 404", again.Code)
	}
	ownerID := httptest.NewRecorder()
	handler.ServeHTTP(ownerID, ownerSession.request(http.MethodDelete, "/api/viewers/"+owner.ID, ""))
	if ownerID.Code != http.StatusNotFound {
		t.Fatalf("removing an owner through the viewer API = %d, want 404", ownerID.Code)
	}

	rows, err := pool.Query(ctx, `SELECT action, target_id FROM audit_log WHERE actor=$1 AND action LIKE 'viewer.%' ORDER BY ts, action`, ownerEmail)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var entries []string
	for rows.Next() {
		var action, target string
		if err := rows.Scan(&action, &target); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, action+" "+target)
	}
	if len(entries) != 2 || !strings.Contains(strings.Join(entries, ";"), "viewer.create "+viewer.Data.ID) || !strings.Contains(strings.Join(entries, ";"), "viewer.remove "+viewer.Data.ID) {
		t.Fatalf("the audit log of the owner holds %v, want one create and one remove of the viewer", entries)
	}
}

func TestViewerSessionIsReadOnlyOnTheRealDatabaseIntegration(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := db.Migrate(ctx, pool, "up"); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(store, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 20, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	tag := hex.EncodeToString(suffix[:])
	ownerEmail, viewerEmail := "owner-ro-"+tag+"@example.test", "viewer-ro-"+tag+"@example.test"
	const password, newPassword = "integration password one", "integration password two"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SeedAdmin(ctx, ownerEmail, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.NewViewerService(store).Create(ctx, viewerEmail, password); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE lower(email) IN ($1,$2)`, ownerEmail, viewerEmail)
		_, _ = pool.Exec(ctx, `DELETE FROM audit_log WHERE actor IN ($1,$2)`, ownerEmail, viewerEmail)
	})
	handler := server.NewHandler(server.Options{Auth: service, Viewers: auth.NewViewerService(store), Audit: &audit.Store{DB: pool},
		OwnerNodes: &ownerapi.Store{DB: pool}})
	viewer := signIn(t, handler, viewerEmail, password)

	nodesBefore := count(t, ctx, pool, `SELECT count(*) FROM nodes`)
	read := httptest.NewRecorder()
	handler.ServeHTTP(read, viewer.request(http.MethodGet, "/api/nodes", ""))
	if read.Code != http.StatusOK {
		t.Fatalf("a viewer reading the nodes = %d %s, want 200", read.Code, read.Body.String())
	}
	for _, attempt := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/nodes", `{"name":"viewer-made-` + tag + `","expectedDown":300,"expectedUp":100}`},
		{http.MethodPost, "/api/viewers", fmt.Sprintf(`{"email":"another-%s@example.test","password":%q}`, tag, password)},
		{http.MethodPost, "/api/settings/enrolment-key", `{}`},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, viewer.request(attempt.method, attempt.path, attempt.body))
		if response.Code != http.StatusForbidden {
			t.Fatalf("%s %s as a viewer = %d %s, want 403", attempt.method, attempt.path, response.Code, response.Body.String())
		}
	}
	for _, path := range []string{"/api/viewers", "/api/audit"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, viewer.request(http.MethodGet, path, ""))
		if response.Code != http.StatusForbidden {
			t.Fatalf("GET %s as a viewer = %d, want 403", path, response.Code)
		}
	}
	if got := count(t, ctx, pool, `SELECT count(*) FROM nodes`); got != nodesBefore {
		t.Fatalf("a refused viewer write changed the database: %d nodes, was %d", got, nodesBefore)
	}
	if got := count(t, ctx, pool, `SELECT count(*) FROM users WHERE email LIKE 'another-%'`); got != 0 {
		t.Fatalf("a refused viewer write created %d users", got)
	}

	passwordChange := httptest.NewRecorder()
	handler.ServeHTTP(passwordChange, viewer.request(http.MethodPost, "/api/auth/password", fmt.Sprintf(`{"currentPassword":%q,"newPassword":%q}`, password, newPassword)))
	if passwordChange.Code != http.StatusNoContent && passwordChange.Code != http.StatusOK {
		t.Fatalf("a viewer changing its own password = %d %s", passwordChange.Code, passwordChange.Body.String())
	}
	signIn(t, handler, viewerEmail, newPassword)

	rejected := count(t, ctx, pool, `SELECT count(*) FROM audit_log WHERE actor=$1 AND action='role.rejected'`, viewerEmail)
	if rejected != 3 {
		t.Fatalf("the audit log holds %d rejected writes of the viewer, want 3", rejected)
	}
	// A viewer changing its own password is a credential change, so JOOST-192 revokes its API tokens, ends its
	// other sessions and records one entry for it. The entry is named here rather than allowed by a looser
	// filter, so a different action appearing in a viewer's audit log still fails this test.
	if reset := count(t, ctx, pool, `SELECT count(*) FROM audit_log WHERE actor=$1 AND action='auth.credentials_reset'`, viewerEmail); reset != 1 {
		t.Fatalf("the audit log holds %d credential-reset entries of the viewer, want 1", reset)
	}
	if other := count(t, ctx, pool, `SELECT count(*) FROM audit_log WHERE actor=$1 AND action NOT IN ('role.rejected', 'auth.password', 'auth.credentials_reset')`, viewerEmail); other != 0 {
		t.Fatalf("the audit log holds %d other entries of the viewer", other)
	}
}

func count(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// AC1 of JOOST-192, on the real database: an owner with two API access tokens, one of them with no expiry,
// and two sessions. After the password is changed through the service the API uses, both tokens read as
// revoked and authentication with either is refused, while the caller's own rotated session still works.
func TestAC1PasswordChangeRevokesEveryTokenIntegration(t *testing.T) {
	pool, ctx := integrationPool(t)
	if err := db.Migrate(ctx, pool, "up"); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(store, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 20, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	ownerEmail := "owner-ac1-" + hex.EncodeToString(suffix[:]) + "@example.test"
	const password, newPassword = "integration password one", "integration password two"
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SeedAdmin(ctx, ownerEmail, hash); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE lower(email)=$1`, ownerEmail)
		_, _ = pool.Exec(ctx, `DELETE FROM audit_log WHERE actor=$1`, ownerEmail)
	})

	// A sign-in replaces an anonymous session, so each one starts from its own.
	anonymousFirst, err := service.Bootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Login(ctx, anonymousFirst.Token, ownerEmail, password, "203.0.113.5")
	if err != nil || first.Identity == nil {
		t.Fatalf("first sign-in: %v", err)
	}
	anonymousSecond, err := service.Bootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Login(ctx, anonymousSecond.Token, ownerEmail, password, "203.0.113.6")
	if err != nil || second.Identity == nil {
		t.Fatalf("second sign-in: %v", err)
	}
	userID := first.Identity.ID

	tokens := &apitoken.Store{DB: pool}
	_, rawEndless, err := tokens.Create(ctx, userID, apitoken.CreateInput{Name: "no expiry", Scope: apitoken.Full})
	if err != nil {
		t.Fatalf("token without an expiry: %v", err)
	}
	expiry := time.Now().Add(24 * time.Hour)
	_, rawExpiring, err := tokens.Create(ctx, userID, apitoken.CreateInput{Name: "with expiry", Scope: apitoken.Full, ExpiresAt: &expiry})
	if err != nil {
		t.Fatalf("token with an expiry: %v", err)
	}
	for name, raw := range map[string]string{"no expiry": rawEndless, "with expiry": rawExpiring} {
		if _, err := tokens.Authenticate(ctx, raw); err != nil {
			t.Fatalf("the %s token must work before the password changes: %v", name, err)
		}
	}

	rotated, err := service.ChangePassword(ctx, first.Token, password, newPassword, "203.0.113.5")
	if err != nil {
		t.Fatalf("change password: %v", err)
	}

	var live int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_access_tokens WHERE user_id=$1 AND revoked_at IS NULL`, userID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("%d tokens are still unrevoked after the password changed", live)
	}
	for name, raw := range map[string]string{"no expiry": rawEndless, "with expiry": rawExpiring} {
		if _, err := tokens.Authenticate(ctx, raw); err == nil {
			t.Fatalf("the %s token still authenticates after the password changed", name)
		}
	}
	if view, err := service.Session(ctx, rotated.Token); err != nil || view.Identity == nil {
		t.Fatalf("the caller's own rotated session must still work: %v", err)
	}
	if _, err := service.Session(ctx, second.Token); err == nil {
		t.Fatal("the other session must be gone after the password changed")
	}
}
