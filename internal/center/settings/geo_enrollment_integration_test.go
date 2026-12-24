//go:build integration

package settings

import (
	"testing"

	"github.com/jooservices/speedtest/internal/center/geo"
)

func TestEnrollmentRotationPreservesGeoEnvironmentUntilFirstSettingsSave(t *testing.T) {
	pool := settingsPool(t)
	ctx := t.Context()
	store := NewPostgresStore(pool, integrationCipher(t), Defaults(""))
	t.Setenv("SPEEDTEST_GEOLITE2_AUTO_UPDATE", "false")
	reader := geo.StoredSettings{Source: store, Fallback: geo.EnvironmentSettings{}}
	assertEnabled := func(stage string, want bool) {
		t.Helper()
		cfg, err := reader.Read(ctx)
		if err != nil || cfg.AutoUpdate != want {
			t.Fatalf("%s: automatic updates = %t, want %t; err=%v", stage, cfg.AutoUpdate, want, err)
		}
	}
	assertEnabled("before any preferences", false)
	if _, err := store.RotateEnrollmentKey(ctx); err != nil {
		t.Fatal(err)
	}
	assertEnabled("after enrollment-key rotation", false)
	if pendingSignal(store.GeoUpdaterChanged()) {
		t.Fatal("rotating an enrollment key woke the updater")
	}
	view, etag, err := store.Get(ctx)
	if err != nil || !view.EnrollKeyConfigured {
		t.Fatalf("enrollment flag is missing: %v", err)
	}
	input := validInputWithSecrets()
	input.GeoKey = nil
	input.GeoAutoUpdate = true
	if _, _, err := store.Replace(ctx, etag, input); err != nil {
		t.Fatal(err)
	}
	if !pendingSignal(store.GeoUpdaterChanged()) {
		t.Fatal("the first settings save did not wake the updater")
	}
	assertEnabled("after the explicit settings save", true)
	if _, err := store.RotateEnrollmentKey(ctx); err != nil {
		t.Fatal(err)
	}
	assertEnabled("after subsequent rotation", true)
}
