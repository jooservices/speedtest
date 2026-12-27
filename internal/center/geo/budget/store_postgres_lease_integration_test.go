//go:build integration

package budget

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAC2LeaseExpiresAfterACrashAndIgnoresAStaleReleaseIntegration(t *testing.T) {
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	const provider, window = "freeipapi", "freeipapi-window"
	const hold = 5 * time.Second
	for _, tc := range []struct {
		perMinute int
		spacing   time.Duration
	}{{60, 1010 * time.Millisecond}, {30, 2010 * time.Millisecond}} {
		if _, err := pool.Exec(ctx, `TRUNCATE geo_provider_usage`); err != nil {
			t.Fatal(err)
		}
		limits := map[string]Limit{
			provider: {PerMinute: tc.perMinute, DatabaseClock: true},
			window:   {PerMinute: tc.perMinute, MinuteWindow: true, DatabaseClock: true},
		}
		// A new broker per attempt stands for a restarted or peer Center.
		acquire := func(at time.Time, want bool) Lease {
			t.Helper()
			clock.set(at)
			broker, err := New(limits, scriptedPostgresStore(pool, clock), 0)
			if err != nil {
				t.Fatal(err)
			}
			lease, ok, err := broker.Acquire(ctx, Interactive, hold, provider, window)
			if err != nil || ok != want {
				t.Fatalf("%d/min at %s: acquire=(%v,%v), want %v", tc.perMinute, at.Format("15:04:05.000"), ok, err, want)
			}
			return lease
		}
		expectUsed := func(want int) {
			t.Helper()
			if used, err := scriptedPostgresStore(pool, clock).usedAtDatabaseTime(ctx, provider); err != nil || used != want {
				t.Fatalf("daily count=(%d,%v), want %d", used, err, want)
			}
		}
		start := time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)
		crashed := acquire(start, true) // never released in time
		acquire(start.Add(tc.spacing), false)
		acquire(start.Add(hold+tc.spacing-time.Millisecond), false)
		expectUsed(1)
		takeover := start.Add(hold + tc.spacing)
		successor := acquire(takeover, true)
		expectUsed(2)

		clock.set(takeover.Add(time.Millisecond))
		nextRequestAt := func() time.Time {
			t.Helper()
			var next time.Time
			if err := pool.QueryRow(ctx, `SELECT next_request_at FROM geo_provider_usage WHERE provider=$1 AND lease_token IS NOT NULL`, window).Scan(&next); err != nil {
				t.Fatal(err)
			}
			return next
		}
		before := nextRequestAt()
		if err := crashed.Extend(ctx, time.Hour); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("a stale extension reported %v, want ErrLeaseLost", err)
		}
		if after := nextRequestAt(); !after.Equal(before) {
			t.Fatalf("the stale Extend moved the successor's next_request_at from %s to %s", before, after)
		}
		if err := crashed.Release(ctx); err != nil {
			t.Fatal(err)
		}
		if after := nextRequestAt(); !after.Equal(before) {
			t.Fatalf("the stale Release moved the successor's next_request_at from %s to %s", before, after)
		}
		acquire(takeover.Add(tc.spacing), false) // the stale release did not free the successor's lease

		completed := takeover.Add(3 * time.Second)
		clock.set(completed)
		if err := successor.Extend(ctx, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		acquire(takeover.Add(hold), false) // a shorter extension did not shorten the lease
		clock.set(completed)
		if err := successor.Release(ctx); err != nil {
			t.Fatal(err)
		}
		acquire(completed.Add(tc.spacing-time.Millisecond), false)
		expectUsed(2)
		extended := acquire(completed.Add(tc.spacing), true)
		expectUsed(3)
		received := completed.Add(2 * tc.spacing)
		clock.set(received)
		const advertised = 65 * time.Second
		if err := extended.Extend(ctx, advertised); err != nil {
			t.Fatal(err)
		}
		acquire(received.Add(advertised-time.Millisecond), false) // the stale Extend of an hour above is not in force either
		last := acquire(received.Add(advertised), true)
		expectUsed(4)

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := last.Release(cancelled); err == nil {
			t.Fatal("a release that could not be written reported success")
		}
		if err := last.Extend(cancelled, advertised); err == nil {
			t.Fatal("an extension that could not be written reported success")
		}

		broken := scriptedPostgresStore(pool, clock)
		broken.databaseNow = func(context.Context, DB) (time.Time, error) { return time.Time{}, errors.New("no clock") }
		if err := broken.releaseAtDatabaseTime(ctx, window, "token", tc.spacing); err == nil {
			t.Fatal("a release without a database time reported success")
		}
		if err := broken.extendAtDatabaseTime(ctx, window, "token", advertised); err == nil {
			t.Fatal("an extension without a database time reported success")
		}
		unclocked, err := New(limits, broken, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := unclocked.Acquire(ctx, Interactive, hold, provider, window); ok || err == nil {
			t.Fatalf("acquire without a database time=(%v,%v)", ok, err)
		}
		compatible, err := New(limits, struct{ Store }{broken}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := compatible.Acquire(ctx, Interactive, hold, provider, window); ok || err == nil {
			t.Fatalf("acquire on a store without a database clock=(%v,%v)", ok, err)
		}
	}
}
