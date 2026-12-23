// Package geo provides offline City/ASN lookups and verified GeoLite2 updates.
package geo

import (
	"context"
	"errors"
	"os"
	"strconv"
)

// UpdaterConfig contains settings read once at the start of an updater run.
// Implementations must never log the returned licence key.
type UpdaterConfig struct {
	LicenseKey string
	AutoUpdate bool
}

// UpdaterSettings reads current configuration for each updater run.
type UpdaterSettings interface {
	Read(context.Context) (UpdaterConfig, error)
}

const licenseKeyEnv = "SPEEDTEST_GEOLITE2_LICENSE_KEY"

// EnvironmentSettings reads current environment values on every update run.
type EnvironmentSettings struct{}

// ReadLicenseKey returns only the environment key, so a saved update switch
// never depends on SPEEDTEST_GEOLITE2_AUTO_UPDATE being valid.
func (EnvironmentSettings) ReadLicenseKey(context.Context) (string, error) {
	return os.Getenv(licenseKeyEnv), nil
}

func (EnvironmentSettings) Read(context.Context) (UpdaterConfig, error) {
	config := UpdaterConfig{LicenseKey: os.Getenv(licenseKeyEnv), AutoUpdate: true}
	raw := os.Getenv("SPEEDTEST_GEOLITE2_AUTO_UPDATE")
	if raw == "" {
		return config, nil
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		return UpdaterConfig{}, errors.New("SPEEDTEST_GEOLITE2_AUTO_UPDATE must be a boolean")
	}
	config.AutoUpdate = enabled
	return config, nil
}

// StoredSettingsSource supplies the encrypted key and update switch saved by
// the owner. The booleans report whether a settings document has been saved.
type StoredSettingsSource interface {
	ReadGeoUpdaterSettings(context.Context) (licenseKey string, autoUpdate, hasSettings bool, err error)
}

// StoredSettings reads the database at the start of every run. It uses the
// environment key when no saved key exists and environment settings before a
// Settings document has been saved.
type StoredSettings struct {
	Source   StoredSettingsSource
	Fallback UpdaterSettings
}

func (s StoredSettings) Read(ctx context.Context) (UpdaterConfig, error) {
	if s.Source == nil {
		return s.fallback(ctx)
	}
	key, enabled, hasSettings, err := s.Source.ReadGeoUpdaterSettings(ctx)
	if err != nil {
		return UpdaterConfig{}, err
	}
	if hasSettings {
		if key == "" {
			// The saved switch wins, so only the fallback key is read here.
			if key, err = s.fallbackKey(ctx); err != nil {
				return UpdaterConfig{}, err
			}
		}
		return UpdaterConfig{LicenseKey: key, AutoUpdate: enabled}, nil
	}
	fallback, err := s.fallback(ctx)
	if err != nil {
		return UpdaterConfig{}, err
	}
	if key != "" {
		fallback.LicenseKey = key
	}
	return fallback, nil
}

// changeSource is implemented by stored settings that signal committed updater
// changes. The channel holds at most one pending wake-up and carries no values.
type changeSource interface {
	GeoUpdaterChanged() <-chan struct{}
}

func (s StoredSettings) changes() <-chan struct{} {
	if source, ok := s.Source.(changeSource); ok {
		return source.GeoUpdaterChanged()
	}
	return nil
}

// settingsChanges returns nil, which never fires, for settings without change
// signals, such as the environment fallback used without APP_KEY.
func settingsChanges(settings UpdaterSettings) <-chan struct{} {
	if stored, ok := settings.(interface{ changes() <-chan struct{} }); ok {
		return stored.changes()
	}
	return nil
}

// licenseKeySource is implemented by fallbacks that can supply the licence key
// without validating their own update switch. Other fallbacks use Read.
type licenseKeySource interface {
	ReadLicenseKey(context.Context) (string, error)
}

func (s StoredSettings) fallbackKey(ctx context.Context) (string, error) {
	if source, ok := s.Fallback.(licenseKeySource); ok {
		return source.ReadLicenseKey(ctx)
	}
	fallback, err := s.fallback(ctx)
	return fallback.LicenseKey, err
}

func (s StoredSettings) fallback(ctx context.Context) (UpdaterConfig, error) {
	if s.Fallback == nil {
		return UpdaterConfig{AutoUpdate: true}, nil
	}
	return s.Fallback.Read(ctx)
}

// Config contains paths and the download service origin. No IP address is sent
// to that service. Paths must be distinct and writable by the center process.
type Config struct {
	CityPath    string
	ASNPath     string
	IPInfoPath  string
	DownloadURL string
	IPInfoURL   string
	IPInfoToken string
	// AccountID selects the current Basic Auth download API. If absent, the
	// backwards-compatible licence-key download API is used.
	AccountID string
}

// ConfigFromEnv supplies defaults without reading or exposing any secret.
func ConfigFromEnv() Config {
	return Config{
		CityPath:    envDefault("SPEEDTEST_GEOIP_CITY_DB", "data/geoip/GeoLite2-City.mmdb"),
		ASNPath:     envDefault("SPEEDTEST_GEOIP_ASN_DB", "data/geoip/GeoLite2-ASN.mmdb"),
		IPInfoPath:  envDefault("SPEEDTEST_GEOIP_IPINFO_DB", "data/geoip/ipinfo_lite.mmdb"),
		DownloadURL: envDefault("SPEEDTEST_GEOLITE2_DOWNLOAD_URL", "https://download.maxmind.com"),
		IPInfoURL:   envDefault("SPEEDTEST_GEO_IPINFO_MMDB_URL", "https://ipinfo.io/data/ipinfo_lite.mmdb"),
		IPInfoToken: os.Getenv("SPEEDTEST_GEO_IPINFO_TOKEN"),
		AccountID:   os.Getenv("SPEEDTEST_GEOLITE2_ACCOUNT_ID"),
	}
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
