package geo

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/geo/budget"
)

type pacedFallback struct {
	refusals int
	delay    time.Duration
	calls    int
	onCall   func()
}

func (f *pacedFallback) Source() string { return "freeipapi" }

func (f *pacedFallback) Lookup(context.Context, string) (Location, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall()
	}
	if f.calls <= f.refusals {
		return Location{}, &pacingRefusal{delay: f.delay}
	}
	return Location{Country: "US"}, nil
}

func TestPacingWaitIsBounded(t *testing.T) {
	for name, tc := range map[string]struct {
		provider pacedFallback
		calls    int
		refused  bool
	}{
		"slot opens":          {pacedFallback{refusals: 1, delay: time.Millisecond}, 2, false},
		"repeated contention": {pacedFallback{refusals: 100, delay: time.Millisecond}, maxPacingWaits + 1, true},
		"delay too long":      {pacedFallback{refusals: 100, delay: maxPacingWaitTotal + time.Nanosecond}, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			provider := tc.provider
			_, err := budgetedFallback{provider: &provider}.LookupFor(t.Context(), "198.51.100.7", budget.Background)
			if provider.calls != tc.calls || errors.Is(err, ErrBudgetExhausted) != tc.refused || !tc.refused && err != nil {
				t.Fatalf("calls=%d, error=%v; want %d calls, refused=%t", provider.calls, err, tc.calls, tc.refused)
			}
		})
	}
}

func TestPacingWaitHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	provider := &pacedFallback{refusals: 100, delay: maxPacingWaitTotal, onCall: cancel}
	_, err := budgetedFallback{provider: provider}.LookupFor(ctx, "198.51.100.7", budget.Background)
	if !errors.Is(err, context.Canceled) || provider.calls != 1 {
		t.Fatalf("calls=%d, error=%v; want one call and cancellation", provider.calls, err)
	}
}

// slotFallback is a 1/min pacing slot on a fake clock that only the wait seam advances.
type slotFallback struct {
	now, next time.Time
	arrivals  []time.Time
}

func (*slotFallback) Source() string { return "freeipapi" }

func (f *slotFallback) Lookup(ctx context.Context, _ string) (Location, error) {
	if !pacingWaitRequested(ctx) {
		return Location{}, ErrBudgetExhausted
	}
	if f.now.Before(f.next) {
		return Location{}, &pacingRefusal{delay: f.next.Sub(f.now)}
	}
	f.arrivals = append(f.arrivals, f.now)
	f.next = f.now.Add(time.Minute + 10*time.Millisecond)
	return Location{Country: "US", City: "Fixture", Latitude: 1, Longitude: 1}, nil
}

func TestBackfillWaitsOutOnePerMinuteSlot(t *testing.T) {
	slot := &slotFallback{now: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)}
	wait := func(_ context.Context, delay time.Duration) error {
		slot.now = slot.now.Add(delay)
		return nil
	}
	job := &Backfill{Resolver: NewResolver(nil, nil, budgetedFallback{provider: slot, wait: wait})}
	processed, err := job.refreshIndividually(t.Context(),
		[]backfillCandidate{{address: "198.51.100.7"}, {address: "198.51.100.8"}})
	if err != nil || processed != 2 || len(slot.arrivals) != 2 {
		t.Fatalf("processed=%d arrivals=%d error=%v; want 2 and 2", processed, len(slot.arrivals), err)
	}
	if gap := slot.arrivals[1].Sub(slot.arrivals[0]); gap != time.Minute+10*time.Millisecond {
		t.Fatalf("arrivals %v apart", gap)
	}
}

func TestPacingRefusalHasItsOwnOutcome(t *testing.T) {
	for want, err := range map[string]error{
		"pacing_wait":      &pacingRefusal{delay: time.Second},
		"budget_exhausted": ErrBudgetExhausted,
	} {
		if got := lookupOutcome(err); got != want {
			t.Errorf("outcome of %T = %q, want %q", err, got, want)
		}
	}
}
