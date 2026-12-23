package sched

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	_ SlotRunner  = (*slotRecorder)(nil)
	_ SlotSkipper = (*slotRecorder)(nil)
)

// slotRecorder implements every optional runner capability and reports each
// call on events. When release is non-nil, RunSlot blocks until released.
type slotRecorder struct {
	events  chan string
	release chan struct{}
}

func newSlotRecorder(block bool) *slotRecorder {
	r := &slotRecorder{events: make(chan string, 16)}
	if block {
		r.release = make(chan struct{}, 1)
	}
	return r
}

func (r *slotRecorder) Run(context.Context) error {
	r.events <- "run"
	return nil
}

func (r *slotRecorder) RunCommand(_ context.Context, id string) error {
	r.events <- "cmd:" + id
	return nil
}

func (r *slotRecorder) RunEngine(_ context.Context, name string) error {
	r.events <- "engine:" + name
	return nil
}

func (r *slotRecorder) RunSlot(ctx context.Context, sch Schedule, slot time.Time) error {
	r.events <- "slot:" + sch.Engine + "@" + slot.Format(time.RFC3339)
	if r.release != nil {
		select {
		case <-ctx.Done():
		case <-r.release:
		}
	}
	return nil
}

func (r *slotRecorder) SkipSlots(sch Schedule, from, through time.Time) {
	r.events <- "skip:" + sch.Engine + "@" + from.Format(time.RFC3339) + ".." + through.Format(time.RFC3339)
}

func (r *slotRecorder) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-r.events:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("missing %q", want)
	}
}

func (r *slotRecorder) expectNone(t *testing.T) {
	t.Helper()
	select {
	case got := <-r.events:
		t.Fatalf("unexpected %q", got)
	case <-time.After(20 * time.Millisecond):
	}
}

// legacyRunner implements only Runner.
type legacyRunner struct{ runs int }

func (l *legacyRunner) Run(context.Context) error {
	l.runs++
	return nil
}

var optedIn = Schedule{Engine: "ookla", Revision: "r1", Interval: 30 * time.Minute, Offset: time.Minute, Enabled: true}

func startSlotScheduler(t *testing.T, r Runner, jitter time.Duration, engines ...Schedule) (*Scheduler, *fakeClock) {
	t.Helper()
	return startSlotSchedulerLogged(t, r, nil, jitter, engines...)
}

// startSlotSchedulerLogged is startSlotScheduler with an explicit logger.
func startSlotSchedulerLogged(t *testing.T, r Runner, logger *slog.Logger, jitter time.Duration, engines ...Schedule) (*Scheduler, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Unix(0, 0)}
	s := New(r, logger, WithClock(clock), WithJitter(func(time.Duration) time.Duration { return jitter }))
	if len(engines) > 0 {
		s.SetEngines(engines)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return s, clock
}

func TestScheduledRunPassesUTCSlotBeforeJitter(t *testing.T) {
	r := newSlotRecorder(false)
	_, clock := startSlotScheduler(t, r, 3*time.Second, optedIn)
	waitFor(t, func() bool { return clock.pending() > 0 })
	clock.advance(time.Minute + 3*time.Second)
	r.expect(t, "slot:ookla@1970-01-01T00:01:00Z")
	r.expectNone(t)
}

func TestExpiredSlotIsSkippedThroughActual(t *testing.T) {
	r := newSlotRecorder(false)
	_, clock := startSlotScheduler(t, r, 31*time.Minute, optedIn)
	waitFor(t, func() bool { return clock.pending() > 0 })
	clock.advance(32 * time.Minute)
	r.expect(t, "skip:ookla@1970-01-01T00:01:00Z..1970-01-01T00:32:00Z")
	r.expectNone(t)
}

func TestJitterIntoQuietSkipsOnlySlot(t *testing.T) {
	r := newSlotRecorder(false)
	sch := optedIn
	sch.Quiet = QuietHours{Start: "00:02", End: "00:10", Loc: time.UTC}
	_, clock := startSlotScheduler(t, r, 90*time.Second, sch)
	waitFor(t, func() bool { return clock.pending() > 0 })
	clock.advance(150 * time.Second)
	r.expect(t, "skip:ookla@1970-01-01T00:01:00Z..1970-01-01T00:01:00Z")
	r.expectNone(t)
}

func TestOverrunSlotRunsLaterWithoutSkip(t *testing.T) {
	r := newSlotRecorder(true)
	_, clock := startSlotScheduler(t, r, 0, optedIn)
	waitFor(t, func() bool { return clock.pending() > 0 })
	clock.advance(time.Minute)
	r.expect(t, "slot:ookla@1970-01-01T00:01:00Z")
	clock.advance(35 * time.Minute)
	r.release <- struct{}{}
	r.expect(t, "slot:ookla@1970-01-01T00:31:00Z")
	r.expectNone(t)
}

// slotLogBuffer is a concurrency-safe sink for slog handlers.
type slotLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *slotLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *slotLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNamedOverrunDoesNotLogPrematureSkip(t *testing.T) {
	r := newSlotRecorder(true)
	buf := &slotLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(buf, nil))
	_, clock := startSlotSchedulerLogged(t, r, logger, 0, optedIn)
	waitFor(t, func() bool { return clock.pending() > 0 })
	clock.advance(time.Minute)
	r.expect(t, "slot:ookla@1970-01-01T00:01:00Z")
	clock.advance(35 * time.Minute)
	r.release <- struct{}{}
	// The 00:31 slot starts only after the 00:01 run returned through
	// runScheduled, so any overrun log has already been written.
	r.expect(t, "slot:ookla@1970-01-01T00:31:00Z")
	log := buf.String()
	for _, bad := range []string{"skipped next slot(s)", `"skipped":`, "slot expired"} {
		if strings.Contains(log, bad) {
			t.Fatalf("log contains %q for a slot that still runs: %s", bad, log)
		}
	}
	if !strings.Contains(log, "speed test finished") {
		t.Fatalf("log = %q, want first run finished", log)
	}
}

func TestManualEmptyIDRunsLegacyOnce(t *testing.T) {
	r := newSlotRecorder(false)
	s, _ := startSlotScheduler(t, r, 0)
	s.RunNow()
	r.expect(t, "run")
	r.expectNone(t)
	if !s.RequestRun("c1") {
		t.Fatal("request rejected")
	}
	r.expect(t, "cmd:c1")
	r.expectNone(t)
}

func TestDispatchFallback(t *testing.T) {
	slot := time.Unix(60, 0)
	disabled := optedIn
	disabled.Enabled = false
	cases := []struct {
		name string
		id   string
		sch  Schedule
		want string
	}{
		{"opted in", "", optedIn, "slot:ookla@1970-01-01T00:01:00Z"},
		{"no revision", "", Schedule{Engine: "ookla", Enabled: true}, "engine:ookla"},
		{"disabled", "", disabled, "engine:ookla"},
		{"unnamed", "", Schedule{Revision: "r1", Enabled: true}, "run"},
		{"manual empty id", "", Schedule{}, "run"},
		{"command", "c1", optedIn, "cmd:c1"},
	}
	r := newSlotRecorder(false)
	s := New(r, nil)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := s.dispatch(t.Context(), c.id, c.sch, slot); err != nil {
				t.Fatal(err)
			}
			r.expect(t, c.want)
		})
	}

	s.skipSlots(Schedule{Engine: "ookla", Enabled: true}, slot, slot)
	s.skipSlots(disabled, slot, slot)
	r.expectNone(t)
	s.skipSlots(optedIn, slot, slot.Add(time.Minute))
	r.expect(t, "skip:ookla@1970-01-01T00:01:00Z..1970-01-01T00:02:00Z")

	legacy := &legacyRunner{}
	ls := New(legacy, nil)
	if err := ls.dispatch(t.Context(), "", optedIn, slot); err != nil {
		t.Fatal(err)
	}
	ls.skipSlots(optedIn, slot, slot)
	if legacy.runs != 1 {
		t.Fatalf("legacy runs=%d", legacy.runs)
	}
}
