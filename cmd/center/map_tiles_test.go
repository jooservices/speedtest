package main

import (
	"strings"
	"testing"
)

func TestMapTilesFromEnvAC1AC2AC3(t *testing.T) {
	env := func(value string) func(string) string {
		return func(key string) string {
			if key != "SPEEDTEST_MAP_TILES" {
				t.Fatalf("unexpected variable %q", key)
			}
			return value
		}
	}
	for _, value := range []string{"", "osm"} {
		got, err := mapTilesFromEnv(env(value))
		if err != nil || got != value {
			t.Fatalf("value %q: got %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"OSM", "off", "true", "1", " osm", "https://tiles.example/{z}/{x}/{y}.png"} {
		got, err := mapTilesFromEnv(env(value))
		if err == nil || got != "" {
			t.Fatalf("value %q must be rejected, got %q, %v", value, got, err)
		}
		if !strings.Contains(err.Error(), "SPEEDTEST_MAP_TILES") || !strings.Contains(err.Error(), `"osm"`) {
			t.Fatalf("error should advise the accepted value: %v", err)
		}
	}
}
