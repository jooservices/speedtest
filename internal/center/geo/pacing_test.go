package geo

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/geo/budget"
)

var testPacingBound = pacingWaitBound(5 * time.Second)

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
		return Location{}, &pacingRefusal{delay: f.delay, bound: testPacingBound}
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
		"delay too long":      {pacedFallback{refusals: 100, delay: testPacingBound + time.Nanosecond}, 1, true},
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
	provider := &pacedFallback{refusals: 100, delay: testPacingBound, onCall: cancel}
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
		return Location{}, &pacingRefusal{delay: f.next.Sub(f.now), bound: testPacingBound}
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

// leasedSlotDB answers the clock and pacing reads with a slot that reopens after `after`.
type leasedSlotDB struct {
	budget.DB
	now   time.Time
	after time.Duration
}

func (db leasedSlotDB) QueryRow(context.Context, string, ...any) pgx.Row { return db }

func (db leasedSlotDB) Scan(dest ...any) error {
	if len(dest) == 1 {
		*dest[0].(*time.Time) = db.now
		return nil
	}
	next := db.now.Add(db.after)
	*dest[5].(**time.Time) = &next
	return nil
}

func TestPacingWaitBoundSaturates(t *testing.T) {
	const overhead = 64015 * time.Millisecond
	const longest = time.Duration(math.MaxInt64)
	for timeout, want := range map[time.Duration]time.Duration{
		5 * time.Second:        69015 * time.Millisecond,
		10 * time.Second:       74015 * time.Millisecond,
		longest - overhead - 1: longest - 1,
		longest - overhead:     longest,
		longest - overhead + 1: longest,
		longest:                longest,
	} {
		if got := pacingWaitBound(timeout); got != want {
			t.Errorf("pacingWaitBound(%d) = %d, want %d", timeout, got, want)
		}
	}
}

func TestPacingWaitBoundFollowsTheProviderTimeout(t *testing.T) {
	const leased = 70010 * time.Millisecond // 1/min slot held by a peer with a 10s timeout
	for name, tc := range map[string]struct {
		timeout, after time.Duration
		waitable       bool
	}{
		"10s timeout":                {10 * time.Second, leased, true},
		"5s timeout, its own lease":  {5 * time.Second, 65010 * time.Millisecond, true},
		"5s timeout, beyond a lease": {5 * time.Second, leased, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := defaultProviderConfig()
			cfg.FreeIPAPIRequestsPerMinute = 1
			db := leasedSlotDB{now: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC), after: tc.after}
			broker, err := NewBudgetBroker(cfg, budget.NewPostgresStore(db))
			if err != nil {
				t.Fatal(err)
			}
			transport := &freeIPAPIDispatchTransport{budget: broker, hold: tc.timeout}
			err = transport.refusal(withPacingWait(t.Context()))
			var pacing *pacingRefusal
			if !errors.Is(err, ErrBudgetExhausted) || errors.As(err, &pacing) != tc.waitable {
				t.Fatalf("refusal = %#v, want waitable=%t", err, tc.waitable)
			}
			if tc.waitable && (pacing.delay != tc.after+pacingMargin || pacing.delay > pacing.bound) {
				t.Fatalf("delay=%v bound=%v", pacing.delay, pacing.bound)
			}
		})
	}
}

func TestBackfillKeepsItsCursorWhenTheDeadlineCannotBeMet(t *testing.T) {
	slot := &slotFallback{now: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)}
	wait := func(context.Context, time.Duration) error {
		t.Error("waited past the deadline")
		return context.DeadlineExceeded
	}
	db := &backfillMemoryDB{addresses: []string{"198.51.100.7", "198.51.100.8"}}
	job := &Backfill{DB: db, Cache: &backfillMemoryCache{},
		Resolver: NewResolver(nil, nil, budgetedFallback{provider: slot, wait: wait})}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	processed, err := job.RunOnce(ctx)
	if err != nil || processed != 1 || db.cursor != "198.51.100.7" {
		t.Fatalf("processed=%d cursor=%q error=%v; want 1 and the first address", processed, db.cursor, err)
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

func TestFreeIPAPILeaseHoldCoversBothBoundedSettlementsWithoutOverflow(t *testing.T) {
	const settlement = 2 * quotaSettleTimeout
	longest := time.Duration(math.MaxInt64)
	for timeout, want := range map[time.Duration]time.Duration{
		5 * time.Second:          5*time.Second + settlement,
		longest - settlement:     longest,
		longest - settlement + 1: longest,
		longest:                  longest,
	} {
		if got := freeIPAPILeaseHold(timeout); got != want {
			t.Errorf("hold for timeout %d = %d, want %d", timeout, got, want)
		}
	}
}
