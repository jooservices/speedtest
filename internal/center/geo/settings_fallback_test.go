package geo

import (
	"context"
	"errors"
	"testing"
)

// savedGeoSettingsStub reports a synthetic saved key and switch.
type savedGeoSettingsStub struct {
	key     string
	enabled bool
	saved   bool
}

func (s savedGeoSettingsStub) ReadGeoUpdaterSettings(context.Context) (string, bool, bool, error) {
	return s.key, s.enabled, s.saved, nil
}

// readOnlyGeoFallback is an injectable fallback that implements only UpdaterSettings.
type readOnlyGeoFallback struct {
	config UpdaterConfig
	err    error
}

func (f readOnlyGeoFallback) Read(context.Context) (UpdaterConfig, error) {
	return f.config, f.err
}

const syntheticEnvLicence = "synthetic-env-licence"

func setSyntheticGeoEnv(t *testing.T, autoUpdate string) {
	t.Helper()
	t.Setenv(licenseKeyEnv, syntheticEnvLicence)
	t.Setenv("SPEEDTEST_GEOLITE2_AUTO_UPDATE", autoUpdate)
}

func TestStoredSettingsSavedSwitchIgnoresInvalidEnvSwitch(t *testing.T) {
	setSyntheticGeoEnv(t, "not-a-boolean")
	for _, enabled := range []bool{true, false} {
		stored := StoredSettings{Source: savedGeoSettingsStub{enabled: enabled, saved: true}, Fallback: EnvironmentSettings{}}
		got, err := stored.Read(context.Background())
		if err != nil {
			t.Fatalf("saved switch %t with invalid env switch: %v", enabled, err)
		}
		if got.LicenseKey != syntheticEnvLicence || got.AutoUpdate != enabled {
			t.Fatalf("saved switch %t: env key used=%t autoUpdate=%t", enabled, got.LicenseKey == syntheticEnvLicence, got.AutoUpdate)
		}
	}
}

func TestStoredSettingsBeforeSaveKeepsStrictEnvSwitch(t *testing.T) {
	setSyntheticGeoEnv(t, "not-a-boolean")
	for name, source := range map[string]savedGeoSettingsStub{
		"no saved key":               {},
		"saved key without document": {key: "synthetic-saved-licence"},
	} {
		stored := StoredSettings{Source: source, Fallback: EnvironmentSettings{}}
		if _, err := stored.Read(context.Background()); err == nil {
			t.Fatalf("%s: invalid env switch accepted before settings were saved", name)
		}
	}
	if _, err := (StoredSettings{Fallback: EnvironmentSettings{}}).Read(context.Background()); err == nil {
		t.Fatal("no source: invalid env switch accepted")
	}
}

func TestStoredSettingsSavedSwitchKeepsInjectableFallback(t *testing.T) {
	source := savedGeoSettingsStub{saved: true}
	injected := readOnlyGeoFallback{config: UpdaterConfig{LicenseKey: "synthetic-injected-licence", AutoUpdate: true}}
	got, err := (StoredSettings{Source: source, Fallback: injected}).Read(context.Background())
	if err != nil || got.LicenseKey != "synthetic-injected-licence" || got.AutoUpdate {
		t.Fatalf("injected fallback: err=%v injected key used=%t autoUpdate=%t", err, got.LicenseKey == "synthetic-injected-licence", got.AutoUpdate)
	}
	failure := errors.New("synthetic fallback failure")
	if _, err := (StoredSettings{Source: source, Fallback: readOnlyGeoFallback{err: failure}}).Read(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("injected fallback error = %v, want %v", err, failure)
	}
	saved := savedGeoSettingsStub{key: "synthetic-saved-licence", saved: true}
	got, err = (StoredSettings{Source: saved, Fallback: readOnlyGeoFallback{err: failure}}).Read(context.Background())
	if err != nil || got.LicenseKey != "synthetic-saved-licence" {
		t.Fatalf("saved key consulted fallback: err=%v", err)
	}
}
