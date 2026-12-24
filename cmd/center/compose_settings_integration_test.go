//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/geo"
	"github.com/jooservices/speedtest/internal/center/settings"
	"github.com/jooservices/speedtest/internal/shared/config"
)

const geoUpdaterWait = 10 * time.Second

// TestComposedGeoUpdaterUsesStoredLicenceKey proves that the updater composed from the real settings store keeps the
// saved licence key when automatic updates are enabled later without resupplying it, and that the key reaches only
// the download request.
func TestComposedGeoUpdaterUsesStoredLicenceKey(t *testing.T) {
	pool, ctx := openDigestNotificationPool(t)
	t.Setenv("SPEEDTEST_GEOLITE2_LICENSE_KEY", "")

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := config.CenterConfig{AppKey: randomBytes(t, 32), PublicURL: "https://center.example.test"}
	store, _, err := buildPreferences(pool, cfg, logger)
	if err != nil || store == nil {
		t.Fatal("settings store was not built from a random APP_KEY")
	}
	licence := hex.EncodeToString(randomBytes(t, 20))
	updater := geoUpdaterSettings(store)

	saveGeoSettings(t, ctx, store, licence, false, true)
	requireUpdaterConfig(t, ctx, updater, licence, false)
	saveGeoSettings(t, ctx, store, licence, true, false)
	requireUpdaterConfig(t, ctx, updater, licence, true)

	runUpdaterAgainstLoopback(t, updater, licence, logger)
	if bytes.Contains(logs.Bytes(), []byte(licence)) {
		t.Fatal("licence key appeared in logs")
	}
}

// saveGeoSettings merges the updater switch into the saved preferences and supplies the key only when resupply is set.
func saveGeoSettings(t *testing.T, ctx context.Context, store settings.Store, secret string, enabled, resupply bool) {
	t.Helper()
	view, etag, err := store.Get(ctx)
	if err != nil {
		t.Fatal("cannot read settings")
	}
	input := settings.InputOf(view)
	input.GeoAutoUpdate = enabled
	if resupply {
		input.GeoKey = &secret
	}
	saved, _, err := store.Replace(ctx, etag, input)
	if err != nil {
		t.Fatal("cannot save GeoLite2 settings")
	}
	public, err := json.Marshal(saved)
	if err != nil || bytes.Contains(public, []byte(secret)) {
		t.Fatal("saved settings view exposes the licence key")
	}
}

func requireUpdaterConfig(t *testing.T, ctx context.Context, updater geo.UpdaterSettings, secret string, enabled bool) {
	t.Helper()
	got, err := updater.Read(ctx)
	if err != nil {
		t.Fatal("cannot read composed updater settings")
	}
	if got.AutoUpdate != enabled {
		t.Fatalf("AutoUpdate = %v, want %v", got.AutoUpdate, enabled)
	}
	if got.LicenseKey != secret {
		t.Fatal("composed updater did not obtain the stored licence key")
	}
}

// runUpdaterAgainstLoopback runs the real updater against a loopback endpoint that answers 503, waits for the first
// download attempt and then cancels and joins the updater.
func runUpdaterAgainstLoopback(t *testing.T, updater geo.UpdaterSettings, secret string, logger *slog.Logger) {
	t.Helper()
	attempts := make(chan bool, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorized := r.URL.Path == "/app/geoip_download" && r.URL.Query().Get("license_key") == secret
		select {
		case attempts <- authorized:
		default:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	dir := t.TempDir()
	reader, err := geo.Open(geo.Config{
		CityPath:    filepath.Join(dir, "city.mmdb"),
		ASNPath:     filepath.Join(dir, "asn.mmdb"),
		DownloadURL: server.URL,
	}, logger)
	if err != nil {
		t.Fatal("cannot open geo reader")
	}
	defer func() { _ = reader.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reader.Run(ctx, updater)
	}()
	defer joinUpdater(t, cancel, done)

	select {
	case authorized := <-attempts:
		if !authorized {
			t.Fatal("download request did not carry the saved licence key")
		}
	case <-time.After(geoUpdaterWait):
		t.Fatal("updater made no download request")
	}
}

func joinUpdater(t *testing.T, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	cancel()
	select {
	case <-done:
	case <-time.After(geoUpdaterWait):
		t.Fatal("updater did not stop after cancellation")
	}
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal("cannot generate random bytes")
	}
	return raw
}
