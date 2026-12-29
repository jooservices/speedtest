package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// versionFixture enables the offline diagnostic tests without changing the
// default harness. The measurement stays alive long enough to observe its PID.
func versionFixture(ctx context.Context, args []string, stdout, stderr io.Writer) (bool, int) {
	versionOnly := len(args) == 1 && args[0] == "--version"
	path := os.Getenv("SPEEDTEST_FAKE_VERSION_CALLS")
	if path != "" {
		if err := recordVersionFixtureCall(path, versionOnly); err != nil {
			return true, 2
		}
		if !versionOnly {
			return !fixtureWait(ctx, 100*time.Millisecond), 1
		}
	}
	if versionOnly {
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
	return true, 0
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
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	call := "--measure"
	if versionOnly {
		call = "--version"
	}
	_, err = fmt.Fprintln(file, call)
	return errors.Join(err, file.Close())
}
