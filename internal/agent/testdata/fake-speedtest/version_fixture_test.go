package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAC3AC4VersionFixtureReadinessIsBoundedAndFailsClosed(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("SPEEDTEST_FAKE_VERSION_CALLS", calls)
	t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 1.2.0.84 (ea6b6773cf)")

	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:1")
	var stdout, stderr bytes.Buffer
	if handled, code := versionFixture(t.Context(), []string{"--version"}, &stdout, &stderr); !handled || code != 0 {
		t.Fatalf("version fixture: handled=%t code=%d stderr=%q", handled, code, stderr.String())
	}
	if data, err := os.ReadFile(calls + ".ready"); err != nil || string(data) != "ready\n" {
		t.Fatalf("ready marker=%q error=%v", data, err)
	}
	if handled, _ := versionFixture(t.Context(), nil, &stdout, &stderr); handled {
		t.Fatal("measurement did not resume after completed version probe")
	}

	release := filepath.Join(t.TempDir(), "release")
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "release:"+release)
	if handled, _ := versionFixture(t.Context(), nil, &stdout, &stderr); handled {
		t.Fatal("measurement did not resume after explicit release")
	}

	readyCtx, readyCancel := context.WithCancel(t.Context())
	readyCancel()
	stderr.Reset()
	if handled, code := versionFixture(readyCtx, nil, &stdout, &stderr); !handled || code != 1 || !strings.Contains(stderr.String(), "readiness failed") {
		t.Fatalf("canceled ready marker: handled=%t code=%d stderr=%q", handled, code, stderr.String())
	}

	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:0")
	stderr.Reset()
	if handled, code := versionFixture(t.Context(), nil, &stdout, &stderr); !handled || code != 1 || !strings.Contains(stderr.String(), "readiness failed") {
		t.Fatalf("invalid mode: handled=%t code=%d stderr=%q", handled, code, stderr.String())
	}

	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:2")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stderr.Reset()
	if handled, code := versionFixture(ctx, nil, &stdout, &stderr); !handled || code != 1 || !strings.Contains(stderr.String(), "readiness failed") {
		t.Fatalf("canceled wait: handled=%t code=%d stderr=%q", handled, code, stderr.String())
	}
}
