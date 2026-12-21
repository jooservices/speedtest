package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/errtrack"
)

// The build version reaches server-error outcomes through buildHandler even when error tracking is off.
func TestBuildHandlerRecordsBuildReleaseOnServerErrors(t *testing.T) {
	useReleaseForTest(t, "9.9.9-release-test")
	w, logs := serveReadinessWithoutDatabase(t)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz without a database = %d, want 503", w.Code)
	}
	assertReleaseOutcome(t, serverErrorLine(logs), map[string]any{"release": "9.9.9-release-test", "status": float64(503),
		"route": "/readyz", "error_tracking": errtrack.ExportDisabled, "request_id": w.Header().Get("X-Request-ID")})
	if strings.Contains(logs, "probe=1") {
		t.Fatal("the raw path or query reached the server-error log")
	}
}

// useReleaseForTest turns error tracking off and stamps a build version, restoring both afterwards.
func useReleaseForTest(t *testing.T, release string) {
	t.Helper()
	if _, err := errtrack.Init(errtrack.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = errtrack.Init(errtrack.Options{}) })
	previous := version
	version = release
	t.Cleanup(func() { version = previous })
	t.Setenv("SPEEDTEST_MAP_TILES", "")
}

// serveReadinessWithoutDatabase builds the production handler with no services and asks for readiness.
func serveReadinessWithoutDatabase(t *testing.T) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	handler, err := buildHandler(config.CenterConfig{AppEnv: "test"}, services{}, slog.New(slog.NewJSONHandler(&logs, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz?probe=1", nil))
	return w, logs.String()
}

// serverErrorLine returns the last server-error outcome line, or nil when there is none.
func serverErrorLine(logs string) map[string]any {
	var outcome map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) == nil && fields["msg"] == "http request" && fields["level"] == "ERROR" {
			outcome = fields
		}
	}
	return outcome
}

// assertReleaseOutcome checks every expected field and that the raw path is absent.
func assertReleaseOutcome(t *testing.T, outcome, want map[string]any) {
	t.Helper()
	if outcome == nil {
		t.Fatal("no server-error outcome was logged")
	}
	for key, value := range want {
		if outcome[key] != value {
			t.Fatalf("outcome %s = %v, want %v in %v", key, outcome[key], value, outcome)
		}
	}
	if _, leaked := outcome["path"]; leaked {
		t.Fatal("the raw path reached the server-error log")
	}
}
