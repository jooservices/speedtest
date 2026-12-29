package release

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func publish(t *testing.T, dir string, m manifest) {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "release.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
func fixture(t *testing.T) (string, manifest) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"speedtest-agent-linux-amd64": strings.Repeat("a", 64), "speedtest-agent-linux-arm64": strings.Repeat("b", 64)}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("binary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := manifest{Version: "2.0.0", Commit: "abc123", BuiltAt: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), Files: files}
	publish(t, dir, m)
	return dir, m
}
func TestAdvertisementCache(t *testing.T) {
	dir, m := fixture(t)
	now := time.Now()
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test/", Logger: slog.New(slog.NewTextHandler(&logs, nil)), now: func() time.Time { return now }}
	a := c.Advertisement("speedtest-agent/1.0.0")
	if a["version"] != "2.0.0" || a["url"] != "https://center.test/download/speedtest-agent-linux-amd64" || a["sha256"] != strings.Repeat("a", 64) {
		t.Fatal(a)
	}
	a["version"] = "mutated"
	m.Version = "3.0.0"
	m.Files["speedtest-agent-linux-arm64"] = strings.Repeat("B", 64)
	publish(t, dir, m)
	if c.Advertisement("speedtest-agent/1.0.0")["version"] != "2.0.0" {
		t.Fatal("cache not isolated")
	}
	now = now.Add(time.Minute)
	if c.Advertisement("speedtest-agent/1.0.0")["version"] != "3.0.0" {
		t.Fatal("cache did not refresh")
	}
	if c.Advertisement("speedtest-agent/1.0.0 (linux/arm64)")["sha256"] != strings.Repeat("b", 64) {
		t.Fatal("wrong architecture")
	}
	if c.Advertisement("speedtest-agent/1.0.0 (darwin/arm64)") != nil {
		t.Fatal("unsupported platform")
	}
	for _, identity := range []string{"speedtest-agent/3.0.0", "speedtest-agent/4.0.0", "speedtest-agent/0.0.0-dev+abc", "unknown"} {
		if c.Advertisement(identity) != nil {
			t.Fatalf("unsafe advertisement for %s", identity)
		}
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { _ = c.Advertisement("speedtest-agent/1.0.0") })
	}
	wg.Wait()
	var empty *Catalog
	if empty.Advertisement("speedtest-agent/1.0.0") != nil || (&Catalog{}).Advertisement("speedtest-agent/1.0.0") != nil {
		t.Fatal("unconfigured catalog")
	}
}
func TestValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*manifest)
	}{
		{"version", func(m *manifest) { m.Version = "1.2" }},
		{"leading zero", func(m *manifest) { m.Version = "01.2.3" }},
		{"prerelease leading zero", func(m *manifest) { m.Version = "1.2.3-01" }},
		{"too long", func(m *manifest) { m.Version = "1.2.3+" + strings.Repeat("a", 65) }},
		{"commit", func(m *manifest) { m.Commit = "" }},
		{"time", func(m *manifest) { m.BuiltAt = time.Time{} }},
		{"empty", func(m *manifest) { m.Files = nil }},
		{"hash", func(m *manifest) { m.Files["speedtest-agent-linux-amd64"] = "oops" }},
		{"traversal", func(m *manifest) { m.Files["../escape"] = strings.Repeat("a", 64) }},
		{"missing", func(m *manifest) { m.Files["speedtest-agent.service"] = strings.Repeat("c", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, m := fixture(t)
			tc.change(&m)
			publish(t, dir, m)
			if _, err := load(dir); err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
	dir, m := fixture(t)
	for _, v := range []string{"1.2.3", "1.2.3-beta.1", "0.0.0-dev+abc", "1.2.3+build.01"} {
		m.Version = v
		publish(t, dir, m)
		if _, err := load(dir); err != nil {
			t.Fatal(v, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "release.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(dir); err == nil {
		t.Fatal("bad JSON accepted")
	}
}

func TestServedArtifactsLoadWithoutCenterBinaries(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"speedtest-agent-linux-amd64":   strings.Repeat("a", 64),
		"speedtest-agent-linux-arm64":   strings.Repeat("b", 64),
		"speedtest-agent.service":       strings.Repeat("c", 64),
		"speedtest-center-linux-amd64":  strings.Repeat("d", 64),
		"speedtest-migrate-linux-amd64": strings.Repeat("e", 64),
	}
	for _, name := range []string{"speedtest-agent-linux-amd64", "speedtest-agent-linux-arm64", "speedtest-agent.service"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("binary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish(t, dir, manifest{Version: "2.0.0", Commit: "abc123", BuiltAt: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), Files: files})
	loaded, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Files) != 5 {
		t.Fatal(loaded.Files)
	}
	c := &Catalog{Dir: dir, PublicURL: "https://center.test/"}
	got := c.Advertisement("speedtest-agent/1.0.0")
	if got["version"] != "2.0.0" || got["url"] != "https://center.test/download/speedtest-agent-linux-amd64" || got["sha256"] != strings.Repeat("a", 64) {
		t.Fatal(got)
	}
}

func TestAdvertisementUsesDefaultLogger(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	c := &Catalog{Dir: t.TempDir(), PublicURL: "https://center.test"}
	if c.Advertisement("speedtest-agent/1.0.0") != nil || !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "agent release manifest unavailable") {
		t.Fatal(logs.String())
	}
}

func TestMissingAgentBinary(t *testing.T) {
	dir, _ := fixture(t)
	if err := os.Remove(filepath.Join(dir, "speedtest-agent-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	_, err := load(dir)
	if err == nil || err.Error() != "missing release artifact speedtest-agent-linux-amd64" {
		t.Fatalf("got %v", err)
	}
}

// AC1: a manifest that lists a served artifact which is not on disk warns once per quiet period, and the
// warning names the file, because the operator has to know which one to publish.
func TestAC1MissingServedArtifactWarnsOnceNamingTheFile(t *testing.T) {
	dir, _ := fixture(t)
	if err := os.Remove(filepath.Join(dir, "speedtest-agent-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test/", Logger: slog.New(slog.NewTextHandler(&logs, nil)), now: func() time.Time { return now }}
	if c.Advertisement("speedtest-agent/1.0.0") != nil {
		t.Fatal("a missing served artifact must advertise nothing")
	}
	first := strings.Count(logs.String(), "agent release manifest unavailable")
	if first != 1 || !strings.Contains(logs.String(), "speedtest-agent-linux-amd64") || !strings.Contains(logs.String(), "manifest_version=2.0.0") {
		t.Fatalf("want one warning naming the missing file, got %d in %s", first, logs.String())
	}
	start := now
	for minute := 1; minute <= 4; minute++ {
		now = start.Add(time.Duration(minute) * time.Minute)
		if c.Advertisement("speedtest-agent/1.0.0") != nil {
			t.Fatal("still nothing to advertise")
		}
		if strings.Count(logs.String(), "agent release manifest unavailable") != 1 {
			t.Fatalf("an unchanged incident must not warn again before five minutes: %s", logs.String())
		}
	}
	now = start.Add(5 * time.Minute)
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if strings.Count(logs.String(), "agent release manifest unavailable") != 2 || !strings.Contains(logs.String(), "unreadable_seconds=300") {
		t.Fatalf("want a reminder with the actual age at five minutes: %s", logs.String())
	}
}

func TestMissingArtifactWarningSurvivesInvalidMetadata(t *testing.T) {
	dir, m := fixture(t)
	if err := os.Remove(filepath.Join(dir, "speedtest-agent-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	now := start
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", Logger: slog.New(slog.NewTextHandler(&logs, nil)), now: func() time.Time { return now }}
	_ = c.Advertisement("speedtest-agent/1.0.0")

	now = start.Add(time.Minute)
	publish(t, dir, manifest{})
	_ = c.Advertisement("speedtest-agent/1.0.0")
	now = start.Add(2 * time.Minute)
	publish(t, dir, m)
	_ = c.Advertisement("speedtest-agent/1.0.0")
	const missing = "missing release artifact speedtest-agent-linux-amd64"
	if strings.Count(logs.String(), missing) != 1 || strings.Count(logs.String(), "invalid release metadata") != 1 {
		t.Fatalf("want one missing-file warning and one metadata warning: %s", &logs)
	}

	now = start.Add(5 * time.Minute)
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if strings.Count(logs.String(), missing) != 2 || !strings.Contains(logs.String(), "unreadable_seconds=300") {
		t.Fatalf("want a reminder five minutes after the original warning: %s", &logs)
	}
}

func TestMissingArtifactWarningIdentifiesChangedFile(t *testing.T) {
	dir, _ := fixture(t)
	amd64 := filepath.Join(dir, "speedtest-agent-linux-amd64")
	arm64 := filepath.Join(dir, "speedtest-agent-linux-arm64")
	if err := os.Remove(amd64); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test/", Logger: slog.New(slog.NewTextHandler(&logs, nil)), now: func() time.Time { return now }}
	if err := os.Remove(arm64); err != nil {
		t.Fatal(err)
	}
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if !strings.Contains(logs.String(), "speedtest-agent-linux-amd64") {
		t.Fatalf("want the first missing artifact by name: %s", logs.String())
	}
	if err := os.WriteFile(amd64, []byte("binary"), 0600); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	now = now.Add(time.Minute)
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if !strings.Contains(logs.String(), "speedtest-agent-linux-arm64") || !strings.Contains(logs.String(), "unreadable_seconds=60") {
		t.Fatalf("a changed missing artifact must warn promptly: %s", logs.String())
	}
}

func TestMissingArtifactWarningResetsOnRecovery(t *testing.T) {
	dir, _ := fixture(t)
	arm64 := filepath.Join(dir, "speedtest-agent-linux-arm64")
	if err := os.Remove(arm64); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test/", Logger: slog.New(slog.NewTextHandler(&logs, nil)), now: func() time.Time { return now }}
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if !strings.Contains(logs.String(), "unreadable_seconds=0") {
		t.Fatalf("the first warning must have age zero: %s", logs.String())
	}
	if err := os.WriteFile(arm64, []byte("binary"), 0600); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	now = now.Add(time.Minute)
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if c.cached == nil || !c.failedSince.IsZero() || logs.Len() != 0 {
		t.Fatalf("a valid release must clear the failure: %s", logs.String())
	}
	if err := os.Remove(arm64); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	_ = c.Advertisement("speedtest-agent/1.0.0")
	if !strings.Contains(logs.String(), "speedtest-agent-linux-arm64") || !strings.Contains(logs.String(), "unreadable_seconds=0") {
		t.Fatalf("a recurrence must warn immediately with age zero: %s", logs.String())
	}
}

// AC3: a complete release directory advertises the version, the URL and the hash, and logs nothing at all.
func TestAC3CompleteDirectoryAdvertisesAndLogsNothing(t *testing.T) {
	dir, _ := fixture(t)
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test/", Logger: slog.New(slog.NewTextHandler(&logs, nil)), now: func() time.Time { return now }}
	a := c.Advertisement("speedtest-agent/1.0.0")
	if a == nil || a["version"] != "2.0.0" || a["url"] != "https://center.test/download/speedtest-agent-linux-amd64" || a["sha256"] != strings.Repeat("a", 64) {
		t.Fatalf("got %v", a)
	}
	if logs.Len() != 0 {
		t.Fatalf("a complete directory must log nothing: %s", logs.String())
	}
}

func TestInvalidReleaseArtifact(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*manifest)
	}{
		{"name", func(m *manifest) { m.Files["speedtest-center-linux-arm64"] = strings.Repeat("a", 64) }},
		{"hash", func(m *manifest) { m.Files["speedtest-migrate-linux-amd64"] = "not-a-sha256" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, m := fixture(t)
			tc.change(&m)
			publish(t, dir, m)
			_, err := load(dir)
			if err == nil || err.Error() != "invalid release artifact" {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestManifestWithoutServedArtifact(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"speedtest-center-linux-amd64":  strings.Repeat("d", 64),
		"speedtest-migrate-linux-amd64": strings.Repeat("e", 64),
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("binary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish(t, dir, manifest{Version: "2.0.0", Commit: "abc123", BuiltAt: time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC), Files: files})
	_, err := load(dir)
	if err == nil || err.Error() != "missing release artifact: the manifest lists none that the center serves" {
		t.Fatalf("got %v", err)
	}
	var logs bytes.Buffer
	c := &Catalog{Dir: dir, PublicURL: "https://center.test", Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	if c.Advertisement("speedtest-agent/1.0.0") != nil || !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "missing release artifact") {
		t.Fatal(logs.String())
	}
}

func TestUpdateVersion(t *testing.T) {
	for _, tc := range []struct {
		current, target string
		want            bool
	}{
		{"1.2.3", "1.2.4", true}, {"1.9.9", "1.10.0", true}, {"9.9.9", "10.0.0", true},
		{"2.0.0", "1.9.9", false}, {"1.2.3", "1.2.3", false}, {"1.2.3+abc", "1.2.3+def", false},
		{"1.2.3-rc.1", "2.0.0", false}, {"0.0.0-dev+abc", "2.0.0", false}, {"dev", "2.0.0", false},
		{"1.0.0", "bad", false}, {"1.0.0", "2.0.0-rc.1", true}, {"2.0.0", "2.0.0-rc.1", false},
	} {
		got := UpdateVersion("speedtest-agent/"+tc.current+" (linux/arm64)", map[string]any{"version": tc.target})
		if (got != nil) != tc.want || tc.want && got != tc.target {
			t.Errorf("%+v: %v", tc, got)
		}
	}
	if UpdateVersion("1.0.0", nil) != nil {
		t.Fatal("nil advertisement")
	}
}

func TestManifestWriterProcess(t *testing.T) {
	dir := t.TempDir()
	checks := ""
	for _, name := range []string{"speedtest-agent-linux-amd64", "speedtest-agent-linux-arm64", "speedtest-center-linux-amd64", "speedtest-migrate-linux-amd64", "speedtest-agent.service"} {
		checks += strings.Repeat("a", 64) + "  " + name + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte("binary"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(checks), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "../../../scripts/release-manifest.py", dir, "1.2.3", "abcdef", "2026-11-05T00:00:00Z")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("writer: %v: %s", err, output)
	}
	m, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "1.2.3" || m.Commit != "abcdef" || m.BuiltAt.Format(time.RFC3339) != "2026-11-05T00:00:00Z" || len(m.Files) != 5 {
		t.Fatal(m)
	}
	for _, checksum := range m.Files {
		if checksum != strings.Repeat("a", 64) {
			t.Fatal(checksum)
		}
	}
}

func TestArtifactMustBeRegular(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir, _ := fixture(t)
			name := filepath.Join(dir, "speedtest-agent-linux-amd64")
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
			var err error
			if kind == "directory" {
				err = os.Mkdir(name, 0700)
			} else {
				err = os.Symlink("speedtest-agent-linux-arm64", name)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := load(dir); err == nil {
				t.Fatal("nonregular artifact accepted")
			}
		})
	}
}
