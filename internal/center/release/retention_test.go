package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/agent/update"
)

const olderAgent = "speedtest-agent/0.9.0"

func removePublication(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, "release.json")); err != nil {
		t.Fatal(err)
	}
}

func TestAC1AC2LastGoodUntilRecovery(t *testing.T) {
	dir, m := fixture(t)
	removePublication(t, dir)
	now := time.Now()
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", now: func() time.Time { return now }}
	if got := c.Advertisement(olderAgent); got != nil {
		t.Fatalf("cold failure advertised %v", got)
	}
	m.Version = "1.0.0"
	publish(t, dir, m)
	if c.Advertisement(olderAgent) != nil {
		t.Fatal("retried a cold failure during the quiet period")
	}
	check := func(version, hash string) {
		t.Helper()
		got := c.Advertisement(olderAgent)
		if got["version"] != version || got["sha256"] != hash {
			t.Fatalf("want %s with its own checksum, got %v", version, got)
		}
	}
	now = now.Add(time.Minute)
	firstHash := m.Files["speedtest-agent-linux-amd64"]
	check("1.0.0", firstHash)
	removePublication(t, dir)
	now = now.Add(time.Minute)
	check("1.0.0", firstHash)
	m.Version = "2.0.0"
	nextHash := strings.Repeat("c", 64)
	m.Files["speedtest-agent-linux-amd64"] = nextHash
	publish(t, dir, m)
	check("1.0.0", firstHash)
	now = now.Add(time.Minute)
	check("2.0.0", nextHash)

	// A readable manifest with one missing artifact must not expose a
	// partial update, even when this particular platform still exists.
	m.Version = "3.0.0"
	m.Files["speedtest-agent.service"] = strings.Repeat("d", 64)
	publish(t, dir, m)
	now = now.Add(time.Minute)
	check("2.0.0", nextHash)
}

// A request started while v1 was current can reach the catalog after a
// newer request has loaded v2. Its stale timestamp cannot trigger a reload.
func TestAC2OlderRequestCompletesAfterRecovery(t *testing.T) {
	dir, m := fixture(t)
	m.Version = "1.0.0"
	publish(t, dir, m)
	start := time.Now()
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", now: func() time.Time { return start }}
	if c.Advertisement(olderAgent)["version"] != "1.0.0" {
		t.Fatal("missing v1")
	}
	started, resume := make(chan struct{}), make(chan struct{})
	c.now = func() time.Time {
		close(started)
		select {
		case <-resume:
		case <-time.After(5 * time.Second):
			t.Error("newer request could not complete")
		}
		return start.Add(time.Minute)
	}
	late := make(chan map[string]any, 1)
	go func() { late <- c.Advertisement(olderAgent) }()
	<-started
	c.now = func() time.Time { return start.Add(2 * time.Minute) }
	m.Version = "2.0.0"
	publish(t, dir, m)
	got := c.Advertisement(olderAgent)
	m.Version = "1.0.0"
	publish(t, dir, m)
	close(resume)
	completed := <-late
	current := c.Advertisement(olderAgent)
	if got["version"] != "2.0.0" || completed["version"] != "2.0.0" || current["version"] != "2.0.0" {
		t.Fatalf("expected v2 at recovery, late completion and next call, got %v, %v and %v", got, completed, current)
	}
}

func TestAC3UnreadableSecondsAndRecovery(t *testing.T) {
	dir, m := fixture(t)
	now := time.Now()
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", Logger: slog.New(slog.NewJSONHandler(&logs, nil)), now: func() time.Time { return now }}
	_ = c.Advertisement(olderAgent)
	removePublication(t, dir)
	for _, seconds := range []int{0, 60, 120, 180} {
		now = now.Add(time.Minute)
		_ = c.Advertisement(olderAgent)
		_ = c.Advertisement(olderAgent)
		checkWarning(t, &logs, seconds)
	}
	publish(t, dir, m)
	now = now.Add(time.Minute)
	_ = c.Advertisement(olderAgent)
	if logs.Len() != 0 {
		t.Fatal(logs.String())
	}
	removePublication(t, dir)
	now = now.Add(time.Minute)
	_ = c.Advertisement(olderAgent)
	checkWarning(t, &logs, 0)
}

func checkWarning(t *testing.T, logs *bytes.Buffer, seconds int) {
	t.Helper()
	var event struct {
		Seconds *int `json:"unreadable_seconds"`
	}
	if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event.Seconds == nil || *event.Seconds != seconds {
		t.Fatalf("want one warning after %ds, got %s", seconds, logs)
	}
	logs.Reset()
}

type artifactFile string

func (path artifactFile) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != "https://center.test/download/speedtest-agent-linux-amd64" {
		return nil, fmt.Errorf("unexpected artifact %s", req.URL)
	}
	body, err := os.Open(string(path))
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
}

func TestAC4StaleAdvertisementCannotInstallReplacedBytes(t *testing.T) {
	dir, m := fixture(t)
	const name = "speedtest-agent-linux-amd64"
	m.Files[name] = fmt.Sprintf("%x", sha256.Sum256([]byte("binary")))
	publish(t, dir, m)
	now := time.Now()
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", now: func() time.Time { return now }}
	source := func(context.Context) (*update.Release, error) {
		data, err := json.Marshal(c.Advertisement(olderAgent))
		if err != nil {
			return nil, err
		}
		var rel *update.Release
		err = json.Unmarshal(data, &rel)
		return rel, err
	}
	offer, err := source(t.Context())
	if err != nil || offer == nil {
		t.Fatalf("initial offer: %v, %v", offer, err)
	}
	paths := update.Paths{Binary: filepath.Join(t.TempDir(), "installed"), StateDir: t.TempDir(), InboxDir: t.TempDir()}
	if err := os.WriteFile(paths.Binary, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	node := update.Agent{Paths: paths, Version: "0.9.0"}
	if !node.Offer(true, offer) {
		t.Fatal("initial offer rejected")
	}
	removePublication(t, dir)
	now = now.Add(time.Minute)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	apply := update.Applier{Paths: paths, Version: node.Version, Source: source, HTTP: &http.Client{Transport: artifactFile(path)}}
	if err := apply.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkRejected(t, &node)
	if c.CurrentAdvertisement(olderAgent) != nil {
		t.Fatal("retained release announced during a failed refresh")
	}

	// The same version republished with a corrected artifact becomes eligible
	// again, but only once the documented retry gate has expired.
	m.Files[name] = fmt.Sprintf("%x", sha256.Sum256([]byte("replacement")))
	publish(t, dir, m)
	now = now.Add(time.Minute)
	if got := c.CurrentAdvertisement(olderAgent); got == nil || got["sha256"] != m.Files[name] {
		t.Fatalf("recovery not announced with corrected checksum: %v", got)
	}
	corrected, err := source(t.Context())
	if err != nil || corrected == nil {
		t.Fatalf("corrected offer: %v, %v", corrected, err)
	}
	checkCorrectedOffer(t, &node, corrected)
}

// checkCorrectedOffer replays the corrected same-version offer around the retry
// boundary. The six-hour policy is fixed here rather than read from
// update.RetryAfter, so a change to the constant fails this test.
func checkCorrectedOffer(t *testing.T, node *update.Agent, corrected *update.Release) {
	t.Helper()
	const retryPolicy = 6 * time.Hour
	failed, err := time.Parse(time.RFC3339, node.Result().TS)
	if err != nil {
		t.Fatal(err)
	}
	clock := failed.Add(retryPolicy - time.Second)
	node.Now = func() time.Time { return clock }
	if node.Offer(true, corrected) {
		t.Fatal("failed version retried before the six-hour retry policy")
	}
	clock = failed.Add(retryPolicy)
	if !node.Offer(true, corrected) {
		t.Fatal("corrected release not accepted at the six-hour retry boundary")
	}
}

func TestAnnouncementsOnlyFromCurrentManifest(t *testing.T) {
	dir, m := fixture(t)
	now := time.Now()
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", now: func() time.Time { return now }}
	first := c.CurrentAdvertisement(olderAgent)
	if first == nil || first["version"] != m.Version {
		t.Fatalf("missing initial announcement: %v", first)
	}
	removePublication(t, dir)
	now = now.Add(time.Minute)
	if got := c.CurrentAdvertisement(olderAgent); got != nil {
		t.Fatalf("announced retained release after failed refresh: %v", got)
	}
	if got := c.Advertisement(olderAgent); got == nil || got["sha256"] != first["sha256"] {
		t.Fatalf("config did not retain last-good release: %v", got)
	}
	corrected := strings.Repeat("e", 64)
	m.Files["speedtest-agent-linux-amd64"] = corrected
	publish(t, dir, m)
	if got := c.CurrentAdvertisement(olderAgent); got != nil {
		t.Fatalf("announced before the quiet period ended: %v", got)
	}
	now = now.Add(time.Minute)
	got := c.CurrentAdvertisement(olderAgent)
	if got == nil || got["version"] != m.Version || got["sha256"] != corrected {
		t.Fatalf("same-version recovery not announced: %v", got)
	}
	if cfg := c.Advertisement(olderAgent); cfg == nil || cfg["sha256"] != corrected {
		t.Fatalf("config not recovered: %v", cfg)
	}
}

func checkRejected(t *testing.T, node *update.Agent) {
	t.Helper()
	paths := node.Paths
	result := node.Result()
	if result == nil || result.Status != update.StatusFailed || result.Error == nil {
		t.Fatalf("missing failure: %+v", result)
	}
	if !strings.Contains(*result.Error, "checksum mismatch") {
		t.Fatalf("expected checksum rejection, got %s", *result.Error)
	}
	if got, err := os.ReadFile(paths.Binary); err != nil || string(got) != "old" {
		t.Fatalf("installed binary changed: %s, %v", got, err)
	}
	if _, err := os.Stat(paths.Previous()); !os.IsNotExist(err) {
		t.Fatalf("unexpected backup: %v", err)
	}
}
