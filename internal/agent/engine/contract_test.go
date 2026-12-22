package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The same synthetic 80/10 Mbps sample with measured zero latency, in the
// native units of each adapter. Missing optional metrics must stay absent.
func TestAC2AdapterContract(t *testing.T) {
	const common = `"timestamp":"2026-11-03T02:30:15Z",`
	const bytes = `"bytes_sent":1250000,"bytes_received":10000000,`
	fixtures := []struct{ name, key, json string }{
		{"ookla", "SPEEDTEST_OOKLA_BINARY", `{` + common + `"type":"result","ping":{"latency":0},"packetLoss":0,"download":{"bandwidth":10000000,"bytes":10000000},"upload":{"bandwidth":1250000,"bytes":1250000},"server":{"id":1}}`},
		{"librespeed", "SPEEDTEST_LIBRESPEED_BINARY", `[{` + common + bytes + `"download":80,"upload":10,"ping":0,"jitter":0,"server":{"url":"http://127.0.0.1/"}}]`},
		{"speedtestcli", "SPEEDTEST_SPEEDTESTCLI_BINARY", `{` + common + bytes + `"download":80000000,"upload":10000000,"ping":0,"server":{"id":"1","host":"localhost:8080"}}`},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "adapter")
			const script = `#!/bin/sh
case "$CASE" in
 limit) echo 'Too many requests' >&2; exit 1 ;;
 bad) echo '{';;
 slow) exec sleep 5 ;;
 *) echo "$FIXTURE" ;;
esac
`
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv(fixture.key, path)
			t.Setenv("FIXTURE", fixture.json)
			runner, err := NewConfigured(fixture.name, 0)
			if err != nil {
				t.Fatal(err)
			}
			verifyAdapterSuccess(t, runner, fixture.name)
			verifyAdapterFailures(t, runner)
		})
	}
}

func verifyAdapterSuccess(t *testing.T, runner Engine, name string) {
	t.Helper()
	t.Setenv("CASE", "ok")
	r, err := runner.Run(t.Context(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		name string
		got  *float64
		want float64
	}{{"down", r.Down, 80}, {"up", r.Up, 10}, {"ping", r.Ping, 0}} {
		if m.got == nil || *m.got != m.want {
			t.Errorf("incorrect %s measurement", m.name)
		}
	}
	if r.BytesDown != 10000000 || r.BytesUp != 1250000 {
		t.Error("wrong byte counts")
	}
	checkOptionalZero(t, "loss", r.Loss, name == "ookla")
	checkOptionalZero(t, "jitter", r.Jitter, name == "librespeed")
}

func checkOptionalZero(t *testing.T, name string, value *float64, present bool) {
	t.Helper()
	if (value != nil) != present || value != nil && *value != 0 {
		t.Errorf("wrong presence or value for %s", name)
	}
}

func verifyAdapterFailures(t *testing.T, runner Engine) {
	t.Helper()
	for _, tc := range []struct {
		mode string
		want ErrorClass
	}{
		{"limit", RateLimited}, {"bad", InvalidResult}, {"slow", Timeout}, {"cancel", Canceled},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("CASE", tc.mode)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var opts Options
			if tc.want == Timeout {
				opts.Timeout = 50 * time.Millisecond
			}
			if tc.want == Canceled {
				cancel()
			}
			r, err := runner.Run(ctx, opts)
			var failure *RunError
			if !errors.As(err, &failure) || failure.Class != tc.want || r.Error != failure.Error() {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if r.Down != nil || r.Ping != nil || r.Loss != nil {
				t.Fatal("failed run invented measurement")
			}
		})
	}
}
