package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/release"
)

var errReleasePublishFailed = errors.New("publisher unavailable")

// failingReleasePublisher records each attempted event and fails it, as a broken
// event store would, so any call surfaces as a heartbeat error.
type failingReleasePublisher struct{ keys []string }

func (p *failingReleasePublisher) PublishEventTx(_ context.Context, _ pgx.Tx, key, _ string, _ map[string]string) error {
	p.keys = append(p.keys, key)
	return errReleasePublishFailed
}

func writeReleaseManifest(t *testing.T, dir string, body any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "release.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

// releaseManifestFixture mirrors the release package fixture: both agent
// binaries on disk and a valid 2.0.0 manifest listing them.
func releaseManifestFixture(t *testing.T) (string, map[string]any) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"speedtest-agent-linux-amd64": strings.Repeat("a", 64), "speedtest-agent-linux-arm64": strings.Repeat("b", 64)}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("binary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := map[string]any{"version": "2.0.0", "commit": "abc123", "builtAt": time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), "files": files}
	writeReleaseManifest(t, dir, m)
	return dir, m
}

func TestPublishReleaseEventsSkipsRetainedRelease(t *testing.T) {
	dir, m := releaseManifestFixture(t)
	// Inside the bubble time.Sleep only advances the fake clock past the
	// catalog's one-minute refresh gate; no real time passes.
	synctest.Test(t, func(t *testing.T) {
		const node, agent = "node-1", "speedtest-agent/0.9.0"
		events := &failingReleasePublisher{}
		catalog := &release.Catalog{Dir: dir, PublicURL: "https://center.test", Logger: slog.New(slog.DiscardHandler)}
		s := &Postgres{Releases: catalog, Events: events}
		ctx := t.Context()

		if err := s.publishReleaseEvents(ctx, nil, node, agent); !errors.Is(err, errReleasePublishFailed) || len(events.keys) != 1 {
			t.Fatalf("fresh release: want one failing publish, got %v after %v", err, events.keys)
		}

		writeReleaseManifest(t, dir, map[string]any{"version": "not-a-version"})
		time.Sleep(time.Minute)
		if err := s.publishReleaseEvents(ctx, nil, node, agent); err != nil || len(events.keys) != 1 {
			t.Fatalf("retained release reached the publisher: %v after %v", err, events.keys)
		}
		if got := catalog.Advertisement(agent); got == nil || got["version"] != "2.0.0" {
			t.Fatalf("last-good release not retained for configuration: %v", got)
		}

		writeReleaseManifest(t, dir, m)
		time.Sleep(time.Minute)
		if err := s.publishReleaseEvents(ctx, nil, node, agent); !errors.Is(err, errReleasePublishFailed) || len(events.keys) != 2 {
			t.Fatalf("recovered release: want a second failing publish, got %v after %v", err, events.keys)
		}
	})
}
