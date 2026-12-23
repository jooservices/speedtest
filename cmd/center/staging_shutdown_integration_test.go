//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	// fixtureServerShutdownBound mirrors the center's graceful shutdown bound.
	fixtureServerShutdownBound = 10 * time.Second
	// fixtureShutdownWait adds a finite margin so a drain inside the server budget is never cut off.
	fixtureShutdownWait = fixtureServerShutdownBound + 5*time.Second
)

// syncOutput serializes writes from the center (and goroutines it leaves running) with fixture reads.
type syncOutput struct{ mu sync.Mutex }

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (o *syncOutput) writer(buf *bytes.Buffer) io.Writer { return lockedWriter{mu: &o.mu, buf: buf} }

// String concatenates bufs under the same lock their writers use.
func (o *syncOutput) String(bufs ...*bytes.Buffer) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var s string
	for _, b := range bufs {
		s += b.String()
	}
	return s
}

// awaitShutdown cancels the run and waits at most wait for it to return. It reports "" for a clean
// return, phaseShutdownError for a returned error and phaseShutdownTimeout for a stalled drain; the
// error itself is never surfaced so diagnostics carry no raw content.
func awaitShutdown(cancel context.CancelFunc, done <-chan error, wait time.Duration) string {
	cancel()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return phaseShutdownError
		}
		return ""
	case <-timer.C:
		return phaseShutdownTimeout
	}
}

// stick records a shutdown outcome as the failed phase unless an earlier phase already failed, so
// failures from later phases or cleanups cannot relabel it. Empty outcome or nil tracker is a no-op.
func (p *phaseTracker) stick(outcome string) {
	if p == nil || outcome == "" || p.failed != "" {
		return
	}
	p.failed = outcome
}

func TestFixtureShutdownWaitExceedsServerBound(t *testing.T) {
	if fixtureShutdownWait <= fixtureServerShutdownBound {
		t.Fatalf("fixture wait %v must exceed server bound %v", fixtureShutdownWait, fixtureServerShutdownBound)
	}
}

func TestAwaitShutdownDrainBeyondOldBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { <-ctx.Done(); time.Sleep(7 * time.Second); done <- nil }()
		start := time.Now()
		if got := awaitShutdown(cancel, done, fixtureShutdownWait); got != "" {
			t.Fatalf("outcome = %q, want clean", got)
		}
		if elapsed := time.Since(start); elapsed != 7*time.Second {
			t.Fatalf("elapsed = %v, want 7s", elapsed)
		}
	})
}

func TestAwaitShutdownStalledDrainIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		release := make(chan struct{})
		go func() { <-ctx.Done(); <-release; done <- nil }()
		start := time.Now()
		got := awaitShutdown(cancel, done, fixtureShutdownWait)
		elapsed := time.Since(start)
		close(release)
		if got != phaseShutdownTimeout {
			t.Fatalf("outcome = %q, want %q", got, phaseShutdownTimeout)
		}
		if elapsed != fixtureShutdownWait {
			t.Fatalf("elapsed = %v, want %v", elapsed, fixtureShutdownWait)
		}
	})
}

func TestAwaitShutdownReturnedError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { <-ctx.Done(); done <- errors.New("drain failed") }()
		if got := awaitShutdown(cancel, done, fixtureShutdownWait); got != phaseShutdownError {
			t.Fatalf("outcome = %q, want %q", got, phaseShutdownError)
		}
		if ctx.Err() == nil {
			t.Fatal("awaitShutdown did not cancel the run")
		}
	})
}

func TestSyncOutputConcurrentWrites(t *testing.T) {
	var logs, stderr bytes.Buffer
	var out syncOutput
	logW, errW := out.writer(&logs), out.writer(&stderr)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				if _, err := logW.Write([]byte("l")); err != nil {
					t.Error("log write failed")
				}
				if _, err := errW.Write([]byte("e")); err != nil {
					t.Error("stderr write failed")
				}
				_ = out.String(&logs, &stderr)
			}
		})
	}
	wg.Wait()
	if got := len(out.String(&logs, &stderr)); got != 800 {
		t.Fatalf("captured %d bytes, want 800", got)
	}
}

type shutdownFakeT struct {
	cleanups []func()
	failed   bool
	logs     []string
}

func (f *shutdownFakeT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }
func (f *shutdownFakeT) Failed() bool      { return f.failed }
func (f *shutdownFakeT) Log(args ...any)   { f.logs = append(f.logs, fmt.Sprint(args...)) }

func (f *shutdownFakeT) finish() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

func TestPhaseTrackerShutdownAttribution(t *testing.T) {
	fail := func(f *shutdownFakeT) func() { return func() { f.failed = true } }
	cases := []struct {
		name string
		run  func(p *phaseTracker, f *shutdownFakeT)
		want string
	}{
		{"timeout sticks over later cleanup", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseShutdown)
			f.failed = true
			p.stick(phaseShutdownTimeout)
			p.enter(phaseOutputCheck)
			p.enter(phaseCleanup)
			f.Cleanup(fail(f))
		}, phaseShutdownTimeout},
		{"returned error sticks", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseShutdown)
			f.failed = true
			p.stick(phaseShutdownError)
			p.enter(phaseOutputCheck)
		}, phaseShutdownError},
		{"earlier failure beats shutdown outcome", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseReadiness)
			f.failed = true
			p.enter(phaseShutdown)
			p.stick(phaseShutdownTimeout)
		}, phaseReadiness},
		{"fatal in early phase with shutdown cleanup", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseSeed)
			p.enter(phaseBootstrap)
			f.Cleanup(fail(f))
			f.failed = true
		}, phaseBootstrap},
		{"output assertion failure", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseShutdown)
			p.stick("")
			p.enter(phaseOutputCheck)
			f.failed = true
			p.enter(phaseCleanup)
		}, phaseOutputCheck},
		{"unrelated deferred cleanup failure", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseShutdown)
			p.stick("")
			p.enter(phaseOutputCheck)
			p.enter(phaseCleanup)
			f.Cleanup(fail(f))
		}, phaseCleanup},
		{"passing run logs nothing", func(p *phaseTracker, f *shutdownFakeT) {
			p.enter(phaseShutdown)
			p.stick("")
			p.enter(phaseOutputCheck)
			p.enter(phaseCleanup)
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &shutdownFakeT{}
			p := trackPhases(f)
			tc.run(p, f)
			f.finish()
			var want []string
			if tc.want != "" {
				want = []string{phaseMarker + tc.want}
			}
			if fmt.Sprint(f.logs) != fmt.Sprint(want) {
				t.Fatalf("logs = %q, want %q", f.logs, want)
			}
		})
	}
}
