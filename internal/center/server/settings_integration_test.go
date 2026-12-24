//go:build integration

package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/auth"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/settings"
)

func TestSettingsHTTPFlowIntegration(t *testing.T) {
	pool, ctx, _ := openServerIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	hash, err := auth.HashPassword("integration test owner password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,email,password_hash) VALUES ('00000000-0000-4000-8000-000000000901','owner@example.test',$1)`, hash); err != nil {
		t.Fatal(err)
	}
	authStore, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(authStore, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 5, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := settings.NewCipher(hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(Options{Auth: authService, Settings: settings.NewPostgresStore(pool, cipher, settings.Defaults("https://speedtest.example.com"))})
	session, csrf := loginIntegrationOwner(t, handler)
	call := func(method, path, body string, withSession bool, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://center.test"+path, strings.NewReader(body))
		switch {
		case withSession && method == http.MethodGet:
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
		case withSession:
			ownerHTTPWrite(req, session, csrf)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := call(http.MethodGet, "/api/settings", "", false, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("settings without a session = %d", rec.Code)
	}
	first := call(http.MethodGet, "/api/settings", "", true, nil)
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag != `"0"` || responseString(t, first.Body.Bytes(), "data", "theme") != "dark" || responseString(t, first.Body.Bytes(), "data", "centerUrl") != "https://speedtest.example.com" {
		t.Fatalf("defaults = %d etag %q %s", first.Code, tag, first.Body.String())
	}
	body := `{"theme":"light","language":"en","range":"30d","units":"Gbps","timezone":"Asia/Ho_Chi_Minh","hour12":true,"decimals":2,"retentionDays":90,"geoAutoUpdate":false,"engine":"librespeed","maxConcurrent":2,"stagger":false,"quietStart":"23:00","quietEnd":"06:00","centerUrl":"https://speedtest.example.com","geoKey":"super-secret-geo-key","notify":{"email":{"on":true,"to":"ops@example.com","secret":"smtp-password"},"telegram":{"on":false,"to":""},"slack":{"on":false,"to":""},"webhook":{"on":true,"to":"","secret":"https://hooks.example.com/secret-path"}}}`
	if rec := call(http.MethodPut, "/api/settings", body, true, nil); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("PUT without If-Match = %d", rec.Code)
	}
	if rec := call(http.MethodPut, "/api/settings", body, false, map[string]string{"If-Match": tag}); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("PUT without credentials = %d", rec.Code)
	}
	saved := call(http.MethodPut, "/api/settings", body, true, map[string]string{"If-Match": tag})
	if saved.Code != http.StatusOK || saved.Header().Get("ETag") == tag {
		t.Fatalf("PUT = %d %s", saved.Code, saved.Body.String())
	}
	for _, leak := range []string{"super-secret-geo-key", "smtp-password", "secret-path"} {
		if strings.Contains(saved.Body.String(), leak) || strings.Contains(call(http.MethodGet, "/api/settings", "", true, nil).Body.String(), leak) {
			t.Fatalf("secret %q must never be returned", leak)
		}
	}
	var raw string
	if err := pool.QueryRow(ctx, `SELECT coalesce(string_agg(encode(secret_ciphertext,'escape'),''),'') FROM settings WHERE secret_ciphertext IS NOT NULL`).Scan(&raw); err != nil || raw == "" ||
		strings.Contains(raw, "super-secret-geo-key") || strings.Contains(raw, "smtp-password") || strings.Contains(raw, "secret-path") {
		t.Fatalf("secrets must be stored encrypted: %v", err)
	}
	after := call(http.MethodGet, "/api/settings", "", true, nil)
	if responseString(t, after.Body.Bytes(), "data", "theme") != "light" || !strings.Contains(after.Body.String(), `"geoKeyConfigured":true`) || !strings.Contains(after.Body.String(), `"retentionDays":90`) {
		t.Fatalf("saved settings = %s", after.Body.String())
	}
	if rec := call(http.MethodPut, "/api/settings", body, true, map[string]string{"If-Match": tag}); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale PUT = %d", rec.Code)
	}
	invalid := strings.Replace(body, `"decimals":2`, `"decimals":9`, 1)
	rec := call(http.MethodPut, "/api/settings", invalid, true, map[string]string{"If-Match": saved.Header().Get("ETag")})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "decimals") {
		t.Fatalf("invalid PUT = %d %s", rec.Code, rec.Body.String())
	}
	// The shared values reach the rows the retention job and the agent configuration read.
	var retention, engine, quiet string
	if err := pool.QueryRow(ctx, `SELECT (SELECT value #>> '{}' FROM settings WHERE key='retentionDays'), (SELECT value #>> '{}' FROM settings WHERE key='engine'), (SELECT value #>> '{}' FROM settings WHERE key='quietStart')`).Scan(&retention, &engine, &quiet); err != nil ||
		retention != "90" || engine != "librespeed" || quiet != "23:00" {
		t.Fatalf("shared rows = %q %q %q (%v)", retention, engine, quiet, err)
	}

	key := call(http.MethodPost, "/api/settings/enrolment-key", "", true, nil)
	var issued struct {
		Data struct {
			EnrollToken string `json:"enrollToken"`
		} `json:"data"`
	}
	if key.Code != http.StatusCreated || json.Unmarshal(key.Body.Bytes(), &issued) != nil || len(issued.Data.EnrollToken) < 20 {
		t.Fatalf("rotate = %d %s", key.Code, key.Body.String())
	}
	if again := call(http.MethodGet, "/api/settings", "", true, nil); strings.Contains(again.Body.String(), issued.Data.EnrollToken) || !strings.Contains(again.Body.String(), `"enrollKeyConfigured":true`) {
		t.Fatalf("the enrolment key is shown once and then only flagged: %s", again.Body.String())
	}
	if rec := call(http.MethodPost, "/api/settings/enrolment-key", "", false, nil); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("rotate without credentials = %d", rec.Code)
	}
}

// TestSettingsLanguagePatchIntegration covers AC1 to AC3 over HTTP against the real store: a fresh install reads en,
// PATCH saves vi, unsupported values answer 422 and leave vi in place, and PATCH without language keeps vi.
func TestSettingsLanguagePatchIntegration(t *testing.T) {
	pool, ctx, _ := openServerIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	hash, err := auth.HashPassword("integration test owner password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,email,password_hash) VALUES ('00000000-0000-4000-8000-000000000902','owner@example.test',$1)`, hash); err != nil {
		t.Fatal(err)
	}
	authStore, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(authStore, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 5, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := settings.NewCipher(hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandler(Options{Auth: authService, Settings: settings.NewPostgresStore(pool, cipher, settings.Defaults("https://speedtest.example.com"))})
	session, csrf := loginIntegrationOwner(t, handler)
	call := func(method, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://center.test/api/settings", strings.NewReader(body))
		if method == http.MethodGet {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
		} else {
			ownerHTTPWrite(req, session, csrf)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	languageOf := func() string {
		t.Helper()
		rec := call(http.MethodGet, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status = %d: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Data struct {
				Language string `json:"language"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Data.Language
	}

	fresh := call(http.MethodGet, "", nil)
	if got := languageOf(); got != "en" {
		t.Fatalf("fresh language = %q, want en", got)
	}
	tag := fresh.Header().Get("ETag")

	saved := call(http.MethodPatch, `{"language":"vi"}`, map[string]string{"If-Match": tag})
	if saved.Code != http.StatusOK {
		t.Fatalf("PATCH vi status = %d: %s", saved.Code, saved.Body.String())
	}
	if got := languageOf(); got != "vi" {
		t.Fatalf("saved language = %q, want vi", got)
	}
	tag = saved.Header().Get("ETag")

	for _, body := range []string{`{"language":"fr"}`, `{"language":""}`, `{"language":null}`, `{"language":"VI"}`} {
		rec := call(http.MethodPatch, body, map[string]string{"If-Match": tag})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("PATCH %s status = %d, want 422: %s", body, rec.Code, rec.Body.String())
		}
		if got := languageOf(); got != "vi" {
			t.Fatalf("after PATCH %s language = %q, want the saved vi", body, got)
		}
	}

	kept := call(http.MethodPatch, `{"theme":"light"}`, map[string]string{"If-Match": tag})
	if kept.Code != http.StatusOK {
		t.Fatalf("PATCH without language status = %d: %s", kept.Code, kept.Body.String())
	}
	if got := languageOf(); got != "vi" {
		t.Fatalf("PATCH without language changed the language to %q", got)
	}

	assertLegacyEngineNormalized(t, call, pool, kept.Header().Get("ETag"))
}

// legacySettingsCall performs a settings request against the test server.
type legacySettingsCall = func(method, body string, headers map[string]string) *httptest.ResponseRecorder

// assertLegacyEngineNormalized seeds an engine that an older release could store but this one cannot run. It proves
// that sending that engine explicitly is still rejected with 422 and leaves the state unchanged, and that an
// unrelated save succeeds and stores the runnable engine shown by GET. tag must be the current valid ETag.
func assertLegacyEngineNormalized(t *testing.T, call legacySettingsCall, pool *pgxpool.Pool, tag string) {
	t.Helper()
	ctx := context.Background()
	const legacy = "cloudflare"
	seedLegacyEngine(ctx, t, pool, legacy)
	shown := assertLegacyEngineRead(ctx, t, call, pool, legacy, tag)
	assertLegacyEngineRejected(ctx, t, call, pool, legacy, tag, shown)
	assertLegacyEngineSaved(ctx, t, call, pool, tag, shown)
}

func seedLegacyEngine(ctx context.Context, t *testing.T, pool *pgxpool.Pool, legacy string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1, $2::jsonb) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, "engine", `"`+legacy+`"`); err != nil {
		t.Fatalf("seed shared engine: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE settings SET value = jsonb_set(value::jsonb, '{engine}', to_jsonb($1::text)) WHERE key = 'display'`, legacy); err != nil {
		t.Fatalf("seed display engine: %v", err)
	}
}

func storedLegacyEngine(ctx context.Context, t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var engine string
	if err := pool.QueryRow(ctx, `SELECT value::jsonb #>> '{}' FROM settings WHERE key = 'engine'`).Scan(&engine); err != nil {
		t.Fatalf("read shared engine: %v", err)
	}
	return engine
}

func decodeLegacySettings(t *testing.T, rec *httptest.ResponseRecorder) (engine, language string) {
	t.Helper()
	var body struct {
		Data struct {
			Engine   string `json:"engine"`
			Language string `json:"language"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	return body.Data.Engine, body.Data.Language
}

func getLegacySettings(t *testing.T, call legacySettingsCall) *httptest.ResponseRecorder {
	t.Helper()
	rec := call(http.MethodGet, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", rec.Code)
	}
	return rec
}

func assertLegacyEngineRead(ctx context.Context, t *testing.T, call legacySettingsCall, pool *pgxpool.Pool, legacy, tag string) string {
	t.Helper()
	first := getLegacySettings(t, call)
	if first.Header().Get("ETag") != tag {
		t.Fatalf("reading a legacy engine moved the ETag")
	}
	shown, _ := decodeLegacySettings(t, first)
	if shown == "" || shown == legacy {
		t.Fatalf("GET engine = %q, want a runnable engine", shown)
	}
	if got := storedLegacyEngine(ctx, t, pool); got != legacy {
		t.Fatalf("GET rewrote the shared engine to %q", got)
	}
	return shown
}

func assertLegacyEngineRejected(ctx context.Context, t *testing.T, call legacySettingsCall, pool *pgxpool.Pool, legacy, tag, shown string) {
	t.Helper()
	rejected := call(http.MethodPatch, `{"engine":"`+legacy+`"}`, map[string]string{"If-Match": tag})
	if rejected.Code != http.StatusUnprocessableEntity {
		t.Fatalf("PATCH unsupported engine status = %d, want 422", rejected.Code)
	}
	after := getLegacySettings(t, call)
	if after.Header().Get("ETag") != tag {
		t.Fatalf("rejected PATCH moved the ETag")
	}
	if got, _ := decodeLegacySettings(t, after); got != shown {
		t.Fatalf("after rejected PATCH engine = %q, want %q", got, shown)
	}
	if got := storedLegacyEngine(ctx, t, pool); got != legacy {
		t.Fatalf("rejected PATCH changed the shared engine to %q", got)
	}
}

func assertLegacyEngineSaved(ctx context.Context, t *testing.T, call legacySettingsCall, pool *pgxpool.Pool, tag, shown string) {
	t.Helper()
	saved := call(http.MethodPatch, `{"language":"en"}`, map[string]string{"If-Match": tag})
	if saved.Code != http.StatusOK {
		t.Fatalf("unrelated PATCH with a legacy engine status = %d, want 200", saved.Code)
	}
	if saved.Header().Get("ETag") == tag {
		t.Fatalf("unrelated PATCH did not move the ETag")
	}
	if engine, language := decodeLegacySettings(t, saved); engine != shown || language != "en" {
		t.Fatalf("PATCH returned engine %q language %q, want %q and en", engine, language, shown)
	}
	if got := storedLegacyEngine(ctx, t, pool); got != shown {
		t.Fatalf("stored shared engine = %q after save, want normalized %q", got, shown)
	}
	if got, _ := decodeLegacySettings(t, getLegacySettings(t, call)); got != shown {
		t.Fatalf("GET after save engine = %q, want %q", got, shown)
	}
}
