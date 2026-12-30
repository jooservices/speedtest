package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// versionFixture enables the offline diagnostic tests without changing the
// default harness. Tests that need the process to stay observable use a
// bounded readiness handshake instead of assuming a scheduler delay.
func versionFixture(ctx context.Context, args []string, stdout, stderr io.Writer) (bool, int) {
	versionOnly := len(args) == 1 && args[0] == "--version"
	path := os.Getenv("SPEEDTEST_FAKE_VERSION_CALLS")
	if path != "" {
		if err := recordVersionFixtureCall(path, versionOnly); err != nil {
			return true, 2
		}
		if !versionOnly {
			if waitFor := os.Getenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION"); waitFor != "" {
				if !waitForVersionFixtureEvent(ctx, path, waitFor) {
					_, _ = fmt.Fprintln(stderr, "test fixture version readiness failed")
					return true, 1
				}
			} else if !fixtureWait(ctx, 100*time.Millisecond) {
				return true, 1
			}
			return false, 1
		}
	}
	if versionOnly {
		if release := os.Getenv("SPEEDTEST_FAKE_VERSION_RELEASE_FILE"); release != "" && !waitForVersionFixtureEvent(ctx, path, "release:"+release) {
			return true, 1
		}
		delay, _ := time.ParseDuration(os.Getenv("SPEEDTEST_FAKE_VERSION_DELAY"))
		if delay > 0 && !fixtureWait(ctx, delay) {
			return true, 1
		}
	}
	if path == "" {
		return false, 0
	}
	_, _ = fmt.Fprintln(stdout, os.Getenv("SPEEDTEST_FAKE_VERSION_BANNER"))
	_, _ = fmt.Fprintln(stderr, os.Getenv("SPEEDTEST_FAKE_VERSION_STDERR"))
	if strings.HasPrefix(os.Getenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION"), "finish:") {
		if err := appendVersionFixtureLine(path+".ready", "ready"); err != nil {
			return true, 2
		}
	}
	return true, 0
}

// start:N waits until the Nth --version process begins, finish:N until its
// output is written, and release:<file> until a test releases a pinned process.
// Every mode has a finite deadline and also respects caller cancellation.
func waitForVersionFixtureEvent(ctx context.Context, path, spec string) bool {
	parts := strings.SplitN(spec, ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return false
	}
	if parts[0] == "release" {
		return waitForVersionFixtureCondition(ctx, func() bool {
			_, err := os.Stat(parts[1])
			return err == nil
		})
	}
	want, err := strconv.Atoi(parts[1])
	if err != nil || want < 1 {
		return false
	}
	marker := "--version\n"
	switch parts[0] {
	case "start":
	case "finish":
		path += ".ready"
		marker = "ready\n"
	default:
		return false
	}
	return waitForVersionFixtureCondition(ctx, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && strings.Count(string(data), marker) >= want
	})
}

func waitForVersionFixtureCondition(ctx context.Context, ready func() bool) bool {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		if ready() {
			return ctx.Err() == nil
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func fixtureWait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func recordVersionFixtureCall(path string, versionOnly bool) error {
	call := "--measure"
	if versionOnly {
		call = "--version"
	}
	return appendVersionFixtureLine(path, call)
}

func appendVersionFixtureLine(path, line string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, line)
	return errors.Join(err, file.Close())
}
