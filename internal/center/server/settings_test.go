package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/center/settings"
)

// validSettingsPayload is a complete, schema-valid PUT /api/settings body.
const validSettingsPayload = `{"theme":"light","language":"en","range":"24h","units":"auto","timezone":"browser","hour12":false,"decimals":1,"retentionDays":365,"geoAutoUpdate":true,"engine":"ookla","maxConcurrent":1,"stagger":true,"quietStart":"","quietEnd":"","centerUrl":"https://speedtest.example.com","notify":{"email":{"on":true,"to":"ops@example.com"},"telegram":{"on":false,"to":""},"slack":{"on":false,"to":""},"webhook":{"on":false,"to":""}}}`

// fakeStore records calls and returns canned responses.
type fakeStore struct {
	getView      settings.Settings
	getETag      string
	getErr       error
	replaceView  settings.Settings
	replaceETag  string
	replaceErr   error
	issued       settings.IssuedKey
	rotateErr    error
	replaceCalls int
	lastIfMatch  string
	lastInput    settings.SettingsInput
}

func (f *fakeStore) Get(context.Context) (settings.Settings, string, error) {
	return f.getView, f.getETag, f.getErr
}

func (f *fakeStore) Replace(_ context.Context, ifMatch string, input settings.SettingsInput) (settings.Settings, string, error) {
	f.replaceCalls++
	f.lastIfMatch = ifMatch
	f.lastInput = input
	return f.replaceView, f.replaceETag, f.replaceErr
}

func (f *fakeStore) RotateEnrollmentKey(context.Context) (settings.IssuedKey, error) {
	return f.issued, f.rotateErr
}

// settingsHandler signs every request in as the owner (session, CSRF token and origin); the tests that cover
// authentication call newSettingsHandler directly.
func settingsHandler(t *testing.T, store settings.Store) http.Handler {
	t.Helper()
	inner := newSettingsHandler(store)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ownerWrite(r)
		inner.ServeHTTP(w, r)
	})
}

func newSettingsHandler(store settings.Store) http.Handler {
	return newNodeHandler(Options{Settings: store, NodeCredentials: &fakeNodeCredentialService{}})
}

func TestGetSettings(t *testing.T) {
	store := &fakeStore{
		getView: settings.Defaults(""),
		getETag: `"3"`,
	}
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/settings", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("ETag"); got != `"3"` {
		t.Errorf("ETag = %q, want %q", got, `"3"`)
	}
	var body successResponse
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Success || body.Code != http.StatusOK {
		t.Fatalf("envelope = %+v", body)
	}
	if body.Data == nil {
		t.Fatal("data is nil")
	}
}

func TestPutSettings(t *testing.T) {
	store := &fakeStore{
		replaceView: settings.Defaults(""),
		replaceETag: `"4"`,
	}
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(validSettingsPayload))
	request.Header.Set("If-Match", `"3"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.lastIfMatch != `"3"` {
		t.Errorf("If-Match forwarded = %q, want %q", store.lastIfMatch, `"3"`)
	}
	if store.lastInput.Theme != "light" {
		t.Errorf("input theme = %q, want light", store.lastInput.Theme)
	}
	if got := recorder.Header().Get("ETag"); got != `"4"` {
		t.Errorf("ETag = %q, want %q", got, `"4"`)
	}
}

func TestPutSettingsValidationError(t *testing.T) {
	payload := `{"theme":"light","range":"24h","units":"auto","timezone":"browser","hour12":false,"decimals":1,"retentionDays":7,"geoAutoUpdate":true,"engine":"ookla","maxConcurrent":1,"stagger":true,"quietStart":"","quietEnd":"","centerUrl":"https://speedtest.example.com","notify":{"email":{"on":true,"to":"ops@example.com"},"telegram":{"on":false,"to":""},"slack":{"on":false,"to":""},"webhook":{"on":false,"to":""}}}`
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(payload))
	request.Header.Set("If-Match", `"1"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, &fakeStore{}).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", got)
	}
	var body problemResponse
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Type != "/problems/validation" || body.Status != http.StatusUnprocessableEntity {
		t.Fatalf("problem = %+v", body)
	}
	if body.Errors == nil || len(body.Errors["retentionDays"]) == 0 {
		t.Fatalf("errors = %+v, want retentionDays message", body.Errors)
	}
}

func TestPutSettingsMalformedJSON(t *testing.T) {
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"theme":`))
	request.Header.Set("If-Match", `"1"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, &fakeStore{}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestPutSettingsUnknownField(t *testing.T) {
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"unexpected":true}`))
	request.Header.Set("If-Match", `"1"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, &fakeStore{}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestAC1PutSettingsRejectsUnsupportedEngine(t *testing.T) {
	payload := strings.Replace(validSettingsPayload, `"engine":"ookla"`, `"engine":"cloudflare"`, 1)
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(payload))
	request.Header.Set("If-Match", `"3"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, &fakeStore{}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", recorder.Code, recorder.Body.String())
	}
	var body problemResponse
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	message := strings.Join(body.Errors["engine"], " ")
	if !strings.Contains(message, "ookla") || !strings.Contains(message, "librespeed") {
		t.Fatalf("engine error = %q, want allowed engines named", message)
	}
}

func TestAC3SettingsRejectRemovedFieldsWithoutReplacing(t *testing.T) {
	removed := `{"geoProvider":"geolite2","geoFallback":"ip-api","defaultThreads":4,"serverMode":"auto"}`
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			store := &fakeStore{getView: settings.Defaults(""), getETag: `"3"`}
			request := httptest.NewRequest(method, "/api/settings", strings.NewReader(removed))
			request.Header.Set("If-Match", `"3"`)
			recorder := httptest.NewRecorder()
			settingsHandler(t, store).ServeHTTP(recorder, request)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", recorder.Code, recorder.Body.String())
			}
			if store.replaceCalls != 0 {
				t.Fatalf("Replace calls = %d, want 0", store.replaceCalls)
			}
		})
	}
}

// retiredSettingsValues holds distinctive raw values for the retired fields; responses must never echo them.
var retiredSettingsValues = map[string]string{
	"geoProvider":    `"legacy-geo-provider"`,
	"geoFallback":    `"legacy-geo-fallback"`,
	"defaultThreads": `987654321`,
	"serverMode":     `"legacy-server-mode"`,
}

// withRetiredSettings appends the named retired fields to the JSON object base.
func withRetiredSettings(base string, fields ...string) string {
	parts := make([]string, 0, len(fields))
	for _, field := range fields {
		parts = append(parts, `"`+field+`":`+retiredSettingsValues[field])
	}
	extra := strings.Join(parts, ",")
	if base == "{}" {
		return "{" + extra + "}"
	}
	return strings.TrimSuffix(base, "}") + "," + extra + "}"
}

func doSettingsRequest(t *testing.T, store *fakeStore, method, body, ifMatch string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "/api/settings", strings.NewReader(body))
	if ifMatch != "" {
		request.Header.Set("If-Match", ifMatch)
	}
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, request)
	return recorder
}

func assertRetiredSettingsRejected(t *testing.T, recorder *httptest.ResponseRecorder, store *fakeStore, fields []string) {
	t.Helper()
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", recorder.Code, recorder.Body.String())
	}
	if store.replaceCalls != 0 {
		t.Fatalf("Replace calls = %d, want 0", store.replaceCalls)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", got)
	}
	raw := recorder.Body.String()
	for _, value := range []string{"legacy-", "987654321", "FIXTURE_EMAIL", "speedtest.example.com"} {
		if strings.Contains(raw, value) {
			t.Fatalf("response echoes raw input %q: %s", value, raw)
		}
	}
	assertRetiredSettingsBody(t, raw, fields)
}

func assertRetiredSettingsBody(t *testing.T, raw string, fields []string) {
	t.Helper()
	var body problemResponse
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Type != "/problems/badrequest" || body.Status != http.StatusBadRequest || body.Title != retiredSettingsTitle {
		t.Fatalf("problem = %+v", body)
	}
	if body.Detail != retiredSettingsDetail {
		t.Fatalf("detail = %q, want %q", body.Detail, retiredSettingsDetail)
	}
	if len(body.Errors) != len(fields) {
		t.Fatalf("errors = %+v, want exactly %v", body.Errors, fields)
	}
	for _, field := range fields {
		if got := body.Errors[field]; len(got) != 1 || got[0] != retiredSettingsMessage {
			t.Errorf("errors[%s] = %v, want [%q]", field, got, retiredSettingsMessage)
		}
	}
}

func TestAC3SettingsRejectEachRetiredField(t *testing.T) {
	for field := range retiredSettingsValues {
		for _, method := range []string{http.MethodPut, http.MethodPatch} {
			t.Run(method+" "+field, func(t *testing.T) {
				store := &fakeStore{getView: settings.Defaults(""), getETag: `"3"`}
				recorder := doSettingsRequest(t, store, method, withRetiredSettings("{}", field), `"3"`)
				assertRetiredSettingsRejected(t, recorder, store, []string{field})
			})
		}
	}
}

func TestAC3SettingsRejectLegacyFullPayload(t *testing.T) {
	for _, phrase := range []string{"retired", "Omit them", "reload Settings"} {
		if !strings.Contains(retiredSettingsDetail, phrase) {
			t.Fatalf("detail %q does not contain %q", retiredSettingsDetail, phrase)
		}
	}
	legacy := []string{"geoProvider", "geoFallback", "defaultThreads", "serverMode"}
	body := withRetiredSettings(validSettingsPayload, legacy...)
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			view := settings.Defaults("")
			store := &fakeStore{getView: view, getETag: `"3"`, replaceView: view, replaceETag: `"4"`}
			recorder := doSettingsRequest(t, store, method, body, `"3"`)
			assertRetiredSettingsRejected(t, recorder, store, legacy)
		})
	}
}

func TestAC3RetiredFieldsKeepPatchPrecedence(t *testing.T) {
	body := withRetiredSettings("{}", "geoProvider")
	cases := map[string]struct {
		ifMatch string
		want    int
	}{
		"missing If-Match": {ifMatch: "", want: http.StatusPreconditionRequired},
		"stale If-Match":   {ifMatch: `"2"`, want: http.StatusPreconditionFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{getView: settings.Defaults(""), getETag: `"3"`}
			recorder := doSettingsRequest(t, store, http.MethodPatch, body, tc.ifMatch)
			if recorder.Code != tc.want || store.replaceCalls != 0 {
				t.Fatalf("status = %d, Replace calls = %d, want %d and 0", recorder.Code, store.replaceCalls, tc.want)
			}
		})
	}
}

func TestAC3OtherBadBodiesKeepGenericProblem(t *testing.T) {
	const generic = "The request body is not valid JSON or contains unknown fields."
	cases := map[string]string{
		"unknown field":      `{"unexpected":true}`,
		"truncated legacy":   `{"geoProvider":`,
		"nested legacy name": `{"notify":{"geoProvider":"x"}}`,
		"case variant":       `{"GeoProvider":"x"}`,
	}
	for name, payload := range cases {
		for _, method := range []string{http.MethodPut, http.MethodPatch} {
			t.Run(method+" "+name, func(t *testing.T) {
				store := &fakeStore{getView: settings.Defaults(""), getETag: `"3"`}
				recorder := doSettingsRequest(t, store, method, payload, `"3"`)
				var body problemResponse
				if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if recorder.Code != http.StatusBadRequest || body.Detail != generic || len(body.Errors) != 0 || store.replaceCalls != 0 {
					t.Fatalf("status = %d, problem = %+v, Replace calls = %d", recorder.Code, body, store.replaceCalls)
				}
			})
		}
	}
}

func TestAC3SettingsResponseOmitsRemovedFields(t *testing.T) {
	store := &fakeStore{getView: settings.Defaults(""), getETag: `"3"`}
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	for _, key := range []string{`"geoProvider"`, `"geoFallback"`, `"defaultThreads"`, `"serverMode"`} {
		if strings.Contains(recorder.Body.String(), key) {
			t.Errorf("settings response contains removed field %s", key)
		}
	}
}

func TestPutSettingsPreconditionMapping(t *testing.T) {
	t.Run("missing If-Match", func(t *testing.T) {
		store := &fakeStore{replaceErr: settings.ErrPreconditionRequired}
		request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(validSettingsPayload))
		recorder := httptest.NewRecorder()
		settingsHandler(t, store).ServeHTTP(recorder, request)
		if recorder.Code != http.StatusPreconditionRequired {
			t.Fatalf("status = %d, want 428", recorder.Code)
		}
	})
	t.Run("stale", func(t *testing.T) {
		store := &fakeStore{replaceErr: settings.ErrStale}
		request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(validSettingsPayload))
		request.Header.Set("If-Match", `"1"`)
		recorder := httptest.NewRecorder()
		settingsHandler(t, store).ServeHTTP(recorder, request)
		if recorder.Code != http.StatusPreconditionFailed {
			t.Fatalf("status = %d, want 412", recorder.Code)
		}
	})
}

func TestRotateEnrolmentKey(t *testing.T) {
	store := &fakeStore{issued: settings.IssuedKey{EnrollToken: "st_enroll_test", CreatedAt: "2026-11-03T00:00:00Z"}}
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/settings/enrolment-key", nil))

	if recorder.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", recorder.Code)
	}
	var body successResponse
	if err := json.NewDecoder(recorder.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201", body.Code)
	}
	data, ok := body.Data.(map[string]any)
	if !ok || data["enrollToken"] != "st_enroll_test" {
		t.Fatalf("data = %+v, want enrolment token", body.Data)
	}
}

func TestSettingsMethodNotAllowed(t *testing.T) {
	for _, tt := range []struct {
		path, method, allow string
	}{
		{"/api/settings", http.MethodPost, "GET, PUT, PATCH"},
		{"/api/settings/enrolment-key", http.MethodGet, "POST"},
	} {
		recorder := httptest.NewRecorder()
		settingsHandler(t, &fakeStore{}).ServeHTTP(recorder, httptest.NewRequest(tt.method, tt.path, nil))
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s status = %d, want 405", tt.method, tt.path, recorder.Code)
		}
		if got := recorder.Header().Get("Allow"); got != tt.allow {
			t.Errorf("Allow = %q, want %q", got, tt.allow)
		}
	}
}

func TestSettingsNotConfigured(t *testing.T) {
	recorder := httptest.NewRecorder()
	NewHandler(Options{}).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when no settings store is configured", recorder.Code)
	}
}

func TestSettingsRequireTheRightCredentials(t *testing.T) {
	store := &fakeStore{getView: settings.Defaults(""), getETag: `"1"`, replaceView: settings.Defaults(""), replaceETag: `"2"`,
		issued: settings.IssuedKey{EnrollToken: "st_enroll_test"}}
	h := newSettingsHandler(store)
	for _, path := range []string{"/api/settings", "/api/settings/enrolment-key"} {
		if rec := do(h, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without a session = %d, want 401", path, rec.Code)
		}
	}
	if rec := do(h, http.MethodGet, "/api/settings", "", ownerRead); rec.Code != http.StatusOK {
		t.Fatalf("a session may read settings: %d", rec.Code)
	}
	writes := []struct{ method, path, body string }{
		{http.MethodPut, "/api/settings", validSettingsPayload},
		{http.MethodPost, "/api/settings/enrolment-key", ""},
	}
	for _, tc := range writes {
		for name, prepare := range map[string]func(*http.Request){
			"no credentials": nil,
			"session only":   func(r *http.Request) { ownerRead(r); r.Header.Set("If-Match", `"1"`) },
			"wrong origin": func(r *http.Request) {
				ownerRead(r)
				r.Header.Set("Origin", "http://attacker.test")
				r.Header.Set("X-CSRF-Token", "csrf-value")
				r.Header.Set("If-Match", `"1"`)
			},
		} {
			if rec := do(h, tc.method, tc.path, tc.body, prepare); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s %s with %s = %d, want 401 or 403", tc.method, tc.path, name, rec.Code)
			}
		}
		if rec := do(h, tc.method, tc.path, tc.body, ownerWriteWith(map[string]string{"If-Match": `"1"`})); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Errorf("%s %s as the owner = %d", tc.method, tc.path, rec.Code)
		}
	}
	if ownerSettingsRoute("/api/settings/other") || !ownerSettingsRoute("/api/settings") {
		t.Fatal("route matching")
	}
}

// settingsWithLanguage returns the defaults with the given saved language and the ETag a client would hold.
func settingsWithLanguage(language string) *fakeStore {
	view := settings.Defaults("")
	view.Language = language
	return &fakeStore{getView: view, getETag: `"3"`, replaceView: view, replaceETag: `"4"`}
}

func patchSettings(t *testing.T, store *fakeStore, body, ifMatch string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPatch, "/api/settings", strings.NewReader(body))
	if ifMatch != "" {
		request.Header.Set("If-Match", ifMatch)
	}
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, request)
	return recorder
}

// TestPatchSettingsAcceptsVietnamese covers AC1: a saved vi is stored and returned as vi.
func TestPatchSettingsAcceptsVietnamese(t *testing.T) {
	store := settingsWithLanguage("en")
	store.replaceView.Language = "vi"
	recorder := patchSettings(t, store, `{"language":"vi"}`, `"3"`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.lastInput.Language != "vi" {
		t.Errorf("stored language = %q, want vi", store.lastInput.Language)
	}
}

// TestPatchSettingsRejectsUnsupportedLanguage covers AC2: anything other than en or vi answers 422 and nothing is
// stored, so the saved language stays unchanged.
func TestPatchSettingsRejectsUnsupportedLanguage(t *testing.T) {
	tests := map[string]string{
		"fr":    `{"language":"fr"}`,
		"empty": `{"language":""}`,
		"null":  `{"language":null}`,
		"VI":    `{"language":"VI"}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			store := settingsWithLanguage("vi")
			recorder := patchSettings(t, store, body, `"3"`)

			if recorder.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", recorder.Code, recorder.Body.String())
			}
			if store.lastIfMatch != "" {
				t.Errorf("Replace was called for %s; the saved language must not change", name)
			}
			if !strings.Contains(recorder.Body.String(), `"language"`) {
				t.Errorf("422 body does not name the language field: %s", recorder.Body.String())
			}
		})
	}
}

// TestPatchSettingsKeepsLanguageWhenOmitted covers AC3: a PATCH without language keeps the saved value and still
// applies the fields it sends.
func TestPatchSettingsKeepsLanguageWhenOmitted(t *testing.T) {
	store := settingsWithLanguage("vi")
	recorder := patchSettings(t, store, `{"theme":"light"}`, `"3"`)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.lastInput.Language != "vi" {
		t.Errorf("language = %q, want the saved vi", store.lastInput.Language)
	}
	if store.lastInput.Theme != "light" {
		t.Errorf("theme = %q, want the patched light", store.lastInput.Theme)
	}
	if store.lastInput.Range != "7d" {
		t.Errorf("range = %q, want the saved 7d", store.lastInput.Range)
	}
}

func TestPatchSettingsPreconditions(t *testing.T) {
	store := settingsWithLanguage("en")
	if recorder := patchSettings(t, store, `{"theme":"light"}`, ""); recorder.Code != http.StatusPreconditionRequired {
		t.Errorf("missing If-Match status = %d, want 428", recorder.Code)
	}
	if recorder := patchSettings(t, store, `{"theme":"light"}`, `"2"`); recorder.Code != http.StatusPreconditionFailed {
		t.Errorf("stale If-Match status = %d, want 412", recorder.Code)
	}
}

func TestPatchSettingsMalformedBody(t *testing.T) {
	store := settingsWithLanguage("en")
	for _, body := range []string{`null`, `[]`, `{"unexpected":true}`, `{"theme":`} {
		if recorder := patchSettings(t, store, body, `"3"`); recorder.Code != http.StatusBadRequest {
			t.Errorf("body %s status = %d, want 400", body, recorder.Code)
		}
	}
}

// TestPutSettingsKeepsLanguageWhenOmitted covers AC3 for PUT: a body without language keeps the saved language.
func TestPutSettingsKeepsLanguageWhenOmitted(t *testing.T) {
	store := settingsWithLanguage("vi")
	body := strings.Replace(validSettingsPayload, `"language":"en",`, "", 1)
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body))
	request.Header.Set("If-Match", `"3"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.lastInput.Language != "vi" {
		t.Errorf("language = %q, want the saved vi", store.lastInput.Language)
	}
}

// TestPutSettingsRejectsEmptyLanguage covers AC2 for PUT: an explicit empty language is not "omitted" and answers 422.
func TestPutSettingsRejectsEmptyLanguage(t *testing.T) {
	store := settingsWithLanguage("vi")
	body := strings.Replace(validSettingsPayload, `"language":"en"`, `"language":""`, 1)
	request := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body))
	request.Header.Set("If-Match", `"3"`)
	recorder := httptest.NewRecorder()
	settingsHandler(t, store).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422: %s", recorder.Code, recorder.Body.String())
	}
	if store.lastIfMatch != "" {
		t.Error("Replace was called for an empty language")
	}
}
