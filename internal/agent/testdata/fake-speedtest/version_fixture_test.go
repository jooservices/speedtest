package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const readinessDiagnostic = "test fixture version readiness failed"

// readinessOutcome is one in-process fake invocation.
type readinessOutcome struct {
	handled bool
	code    int
	stdout  string
	stderr  string
	elapsed time.Duration
}

// TestAC3AC4VersionFixtureReadinessIsBoundedAndFailsClosed is the canonical
// regression for measurement readiness. Satisfied waits still resume a
// measurement. Each rejected wait is handled, nonzero, and diagnostic, and it
// does not resume a measurement. The five-second bound and the cancel that
// happens after the wait blocks run on the synctest clock, so they do not add
// five real seconds to make test.
func TestAC3AC4VersionFixtureReadinessIsBoundedAndFailsClosed(t *testing.T) {
	t.Run("completed version probe resumes measurement", func(t *testing.T) {
		resetVersionFixtureEnv(t)
		calls := armVersionCalls(t)
		t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 1.2.0.84 (ea6b6773cf)")
		t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:1")

		var stdout, stderr bytes.Buffer
		if handled, code := versionFixture(t.Context(), []string{"--version"}, &stdout, &stderr); !handled || code != 0 {
			t.Fatalf("version fixture: handled=%t code=%d stderr=%q", handled, code, stderr.String())
		}
		if data, err := os.ReadFile(calls + ".ready"); err != nil || string(data) != "ready\n" {
			t.Fatalf("ready marker=%q error=%v", data, err)
		}
		if handled, code := versionFixture(t.Context(), nil, &stdout, &stderr); handled || code == 0 {
			t.Fatalf("measurement did not resume after completed version probe: handled=%t code=%d", handled, code)
		}
		stdout.Reset()
		stderr.Reset()
		if code := run(t.Context(), nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), `"type":"result"`) {
			t.Fatalf("resumed measurement: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}

		release := filepath.Join(t.TempDir(), "release")
		if err := os.WriteFile(release, []byte("released\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "release:"+release)
		if handled, _ := versionFixture(t.Context(), nil, &stdout, &stderr); handled {
			t.Fatal("measurement did not resume after explicit release")
		}
	})

	t.Run("unsatisfied five-second timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:1")
			got := callMeasurement(t.Context())
			if got.elapsed != 5*time.Second {
				t.Fatalf("elapsed %s, want 5s", got.elapsed)
			}
			assertFailedClosed(t, got)
			assertRunDoesNotResume(t, t.Context())
		})
	})

	t.Run("deterministic cancel after wait starts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			calls := armVersionCalls(t)
			t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			done := make(chan readinessOutcome, 1)
			go func() {
				done <- callMeasurement(ctx)
			}()
			// The measurement is durably blocked in the readiness select. The
			// fake clock has not moved, so the five-second deadline is not due.
			synctest.Wait()
			recorded, err := os.ReadFile(calls)
			if err != nil || string(recorded) != "--measure\n" || time.Since(start) != 0 {
				t.Fatalf("wait had not started: recorded=%q elapsed=%s err=%v", recorded, time.Since(start), err)
			}
			cancel()
			synctest.Wait()
			select {
			case got := <-done:
				if got.elapsed != 0 {
					t.Fatalf("cancel waited %s, want immediate", got.elapsed)
				}
				assertFailedClosed(t, got)
			default:
				t.Fatal("cancel after the wait started did not stop readiness")
			}
			assertRunDoesNotResume(t, ctx)
		})
	})

	t.Run("invalid name and malformed spec", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			for _, spec := range []string{"bogus:1", "start:", "nosep", "start:0", "start:nope"} {
				t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", spec)
				got := callMeasurement(t.Context())
				if got.elapsed != 0 {
					t.Fatalf("spec %q waited %s", spec, got.elapsed)
				}
				assertFailedClosed(t, got)
				assertRunDoesNotResume(t, t.Context())
			}
		})
	})

	t.Run("pre-canceled with marker", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			release := filepath.Join(t.TempDir(), "release")
			if err := os.WriteFile(release, []byte("released\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(release); err != nil {
				t.Fatalf("release marker is not visible: %v", err)
			}
			t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "release:"+release)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			got := callMeasurement(ctx)
			if got.elapsed != 0 {
				t.Fatalf("pre-canceled wait took %s", got.elapsed)
			}
			assertFailedClosed(t, got)
			assertRunDoesNotResume(t, ctx)
		})
	})
}

// TestVersionFixtureDelayReleaseAndFallbackWaits covers the bounded waits that
// are not measurement-spec failures: the 100ms fallback, the version delay,
// and the version release file.
func TestVersionFixtureDelayReleaseAndFallbackWaits(t *testing.T) {
	t.Run("measurement fallback wait resumes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			got := callMeasurement(t.Context())
			if got.handled || got.elapsed != 100*time.Millisecond {
				t.Fatalf("fallback = handled %t elapsed %s, want resume after 100ms", got.handled, got.elapsed)
			}
			assertRunResumes(t, t.Context())
		})
	})

	t.Run("measurement fallback honors cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			got := callMeasurement(ctx)
			if !got.handled || got.code == 0 || got.stdout != "" || got.elapsed != 0 {
				t.Fatalf("canceled fallback = %+v", got)
			}
			var stdout, stderr bytes.Buffer
			if code := run(ctx, nil, &stdout, &stderr); code == 0 || strings.Contains(stdout.String(), `"type":"result"`) {
				t.Fatalf("fallback measurement resumed: code=%d stdout=%q", code, stdout.String())
			}
		})
	})

	t.Run("version delay completes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "250ms")
			t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 1.2.0")
			start := time.Now()
			var stdout, stderr bytes.Buffer
			handled, code := versionFixture(t.Context(), []string{"--version"}, &stdout, &stderr)
			if !handled || code != 0 || stdout.String() != "Speedtest by Ookla 1.2.0\n" || time.Since(start) != 250*time.Millisecond {
				t.Fatalf("delay completion: handled=%t code=%d elapsed=%s stdout=%q", handled, code, time.Since(start), stdout.String())
			}
		})
	})

	t.Run("version delay honors cancellation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "2s")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var stdout, stderr bytes.Buffer
			handled, code := versionFixture(ctx, []string{"--version"}, &stdout, &stderr)
			if !handled || code == 0 || stdout.Len() != 0 {
				t.Fatalf("canceled delay: handled=%t code=%d stdout=%q", handled, code, stdout.String())
			}
		})
	})

	t.Run("version release completes", func(t *testing.T) {
		resetVersionFixtureEnv(t)
		armVersionCalls(t)
		release := filepath.Join(t.TempDir(), "release")
		if err := os.WriteFile(release, []byte("released\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SPEEDTEST_FAKE_VERSION_RELEASE_FILE", release)
		t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 1.2.0")
		var stdout, stderr bytes.Buffer
		handled, code := versionFixture(t.Context(), []string{"--version"}, &stdout, &stderr)
		if !handled || code != 0 || stdout.String() != "Speedtest by Ookla 1.2.0\n" {
			t.Fatalf("release completion: handled=%t code=%d stdout=%q stderr=%q", handled, code, stdout.String(), stderr.String())
		}
	})

	t.Run("version release times out", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			resetVersionFixtureEnv(t)
			armVersionCalls(t)
			t.Setenv("SPEEDTEST_FAKE_VERSION_RELEASE_FILE", filepath.Join(t.TempDir(), "missing-release"))
			start := time.Now()
			var stdout, stderr bytes.Buffer
			handled, code := versionFixture(t.Context(), []string{"--version"}, &stdout, &stderr)
			if !handled || code == 0 || stdout.Len() != 0 || time.Since(start) != 5*time.Second {
				t.Fatalf("release timeout: handled=%t code=%d elapsed=%s stdout=%q", handled, code, time.Since(start), stdout.String())
			}
		})
	})
}

// TestVersionFixtureCallLogFailures checks that a call log or ready marker
// which cannot be written is handled and does not become a measurement.
func TestVersionFixtureCallLogFailures(t *testing.T) {
	t.Run("unwritable call log", func(t *testing.T) {
		resetVersionFixtureEnv(t)
		t.Setenv("SPEEDTEST_FAKE_VERSION_CALLS", filepath.Join(t.TempDir(), "missing", "calls"))
		var stdout, stderr bytes.Buffer
		handled, code := versionFixture(t.Context(), nil, &stdout, &stderr)
		if !handled || code != 2 || stdout.Len() != 0 {
			t.Fatalf("call log: handled=%t code=%d stdout=%q", handled, code, stdout.String())
		}
		if code := run(t.Context(), nil, &stdout, &stderr); code != 2 || strings.Contains(stdout.String(), `"type":"result"`) {
			t.Fatalf("call log measurement resumed: code=%d stdout=%q", code, stdout.String())
		}
	})

	t.Run("unwritable ready marker", func(t *testing.T) {
		resetVersionFixtureEnv(t)
		calls := armVersionCalls(t)
		if err := os.Mkdir(calls+".ready", 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:1")
		var stdout, stderr bytes.Buffer
		handled, code := versionFixture(t.Context(), []string{"--version"}, &stdout, &stderr)
		if !handled || code != 2 || strings.Contains(stdout.String(), `"type":"result"`) {
			t.Fatalf("ready marker: handled=%t code=%d stdout=%q", handled, code, stdout.String())
		}
	})
}

// TestVersionFixtureChangedCancellationBranches executes both outcomes of the
// readiness cancellation check. A pre-canceled context returns before the
// ready callback. A callback that cancels is not treated as success.
func TestVersionFixtureChangedCancellationBranches(t *testing.T) {
	t.Run("pre-canceled ready check does not run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			called := 0
			start := time.Now()
			ok := waitForVersionFixtureCondition(ctx, func() bool {
				called++
				return true
			})
			if ok || called != 0 || time.Since(start) != 0 {
				t.Fatalf("pre-canceled ready check ok=%t called=%d elapsed=%s", ok, called, time.Since(start))
			}
		})
	})

	t.Run("cancellation during ready check is not success", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			start := time.Now()
			ok := waitForVersionFixtureCondition(ctx, func() bool {
				cancel()
				return true
			})
			if ok || time.Since(start) != 0 {
				t.Fatalf("cancel during ready check ok=%t elapsed=%s", ok, time.Since(start))
			}
			if !waitForVersionFixtureCondition(t.Context(), func() bool { return true }) {
				t.Fatal("active ready check failed")
			}
		})
	})
}

func resetVersionFixtureEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"SPEEDTEST_FAKE_VERSION_CALLS",
		"SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION",
		"SPEEDTEST_FAKE_VERSION_RELEASE_FILE",
		"SPEEDTEST_FAKE_VERSION_DELAY",
		"SPEEDTEST_FAKE_VERSION_BANNER",
		"SPEEDTEST_FAKE_VERSION_STDERR",
	} {
		t.Setenv(key, "")
	}
}

func armVersionCalls(t *testing.T) string {
	t.Helper()
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("SPEEDTEST_FAKE_VERSION_CALLS", calls)
	return calls
}

func callMeasurement(ctx context.Context) readinessOutcome {
	var stdout, stderr bytes.Buffer
	start := time.Now()
	handled, code := versionFixture(ctx, nil, &stdout, &stderr)
	return readinessOutcome{handled, code, stdout.String(), stderr.String(), time.Since(start)}
}

func assertFailedClosed(t *testing.T, got readinessOutcome) {
	t.Helper()
	if !got.handled || got.code == 0 || got.stdout != "" || !strings.Contains(got.stderr, readinessDiagnostic) {
		t.Fatalf("want handled nonzero with diagnostic and no measurement resume: handled=%t code=%d elapsed=%s stdout=%q stderr=%q",
			got.handled, got.code, got.elapsed, got.stdout, got.stderr)
	}
}

func assertRunDoesNotResume(t *testing.T, ctx context.Context) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(ctx, nil, &stdout, &stderr)
	if code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), readinessDiagnostic) {
		t.Fatalf("measurement resumed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func assertRunResumes(t *testing.T, ctx context.Context) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(ctx, nil, &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), `"type":"result"`) {
		t.Fatalf("measurement did not resume: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
