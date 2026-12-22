package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAC3NotificationRenderingMatchesRecordedFixture(t *testing.T) {
	got, err := json.Marshal(ac3RenderedNotification(t))
	if err != nil {
		t.Fatal(err)
	}
	assertAC3Fixture(t, "ac3_notification.json", got)
}

func ac3RenderedNotification(t *testing.T) map[string]string {
	t.Helper()
	id := "digest-short"
	summary := "Router <long-name> — 3 tests: 2 successful, 1 failed; avg down 125.25 Mbps, avg up 22.50 Mbps"
	payload, err := json.Marshal(map[string]string{
		"period": "Daily period: 2026-11-17 (UTC)", "summary": summary,
		"telegram_summary": summary, "telegram_part": "1", "telegram_parts": "1",
		"link": "https://old-center.example/#/",
	})
	if err != nil {
		t.Fatal(err)
	}
	db := &renderDB{event: []any{"Daily summary", "Command center", time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC), "digest.daily", payload}}
	store := &Store{}
	telegram, err := store.renderDelivery(context.Background(), db, Delivery{EventID: &id, Channel: "telegram"}, "https://new-center.example")
	if err != nil {
		t.Fatal(err)
	}
	mail, err := store.renderDelivery(context.Background(), db, Delivery{EventID: &id, Channel: "email"}, "https://new-center.example")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"email": mail, "telegram": telegram}
}

func assertAC3Fixture(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("recorded fixture %s: %v", name, err)
	}
	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
		t.Fatalf("fixture %s mismatch\n got %s\nwant %s", name, got, want)
	}
}
