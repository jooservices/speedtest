package settings

import (
	"context"
	"encoding/json"
	"errors"
)

type geoDisplaySettings struct {
	AutoUpdate *bool `json:"geoAutoUpdate"`
}

// ReadGeoUpdaterSettings reads the current updater values without exposing the
// licence key through the public settings API.
func (s *PostgresStore) ReadGeoUpdaterSettings(ctx context.Context) (string, bool, bool, error) {
	var display, encrypted []byte
	err := s.pool.QueryRow(ctx, `
		SELECT CASE WHEN `+savedPreferencesSQL+` THEN display.value END, licence.secret_ciphertext
		FROM (SELECT 1) AS seed
		LEFT JOIN settings AS display ON display.key = $1 AND display.value IS NOT NULL
		LEFT JOIN settings AS licence ON licence.key = $2 AND licence.secret_ciphertext IS NOT NULL`, keyDisplay, keyGeoSecret).Scan(&display, &encrypted)
	if err != nil {
		return "", false, false, errors.New("cannot read GeoLite2 updater settings")
	}

	autoUpdate := s.defaults.GeoAutoUpdate
	hasDisplaySettings := display != nil
	if hasDisplaySettings {
		var stored geoDisplaySettings
		if err := json.Unmarshal(display, &stored); err != nil {
			return "", false, false, errors.New("stored GeoLite2 updater settings are malformed")
		}
		if stored.AutoUpdate != nil {
			autoUpdate = *stored.AutoUpdate
		}
	}
	if encrypted == nil {
		return "", autoUpdate, hasDisplaySettings, nil
	}
	if s.cipher == nil {
		return "", false, false, errors.New("cannot decrypt GeoLite2 licence key")
	}
	plain, err := s.cipher.Decrypt(encrypted)
	if err != nil {
		return "", false, false, errors.New("cannot decrypt GeoLite2 licence key")
	}
	return string(plain), autoUpdate, hasDisplaySettings, nil
}
