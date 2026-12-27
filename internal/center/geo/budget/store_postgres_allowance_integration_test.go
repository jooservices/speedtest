//go:build integration

package budget

import (
	"fmt"
	"testing"
	"time"
)

// Admissions are counted on the shared ledger at scripted PostgreSQL instants, so no real minute passes.
func TestAC1LowerConfiguredAllowanceHoldsAcrossMixedSourcesIntegration(t *testing.T) {
	const (
		provider, window = "freeipapi", "freeipapi-window"
		step             = 250 * time.Millisecond
		hold             = 5 * time.Second
		join             = 70 * time.Second
		end              = 200 * time.Second
	)
	for _, thirtyFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("thirty_first=%v", thirtyFirst), func(t *testing.T) {
			pool, ctx := budgetIntegrationPool(t)
			clock := &scriptedDatabaseClock{}
			start := time.Date(2026, time.December, 24, 23, 58, 0, 0, time.UTC)
			// A new broker per attempt stands for a restarted or peer Center.
			acquire := func(at time.Time, perMinute int) (Lease, bool) {
				t.Helper()
				clock.set(at)
				broker, err := New(map[string]Limit{
					provider: {PerMinute: perMinute, DatabaseClock: true},
					window:   {PerMinute: perMinute, MinuteWindow: true, DatabaseClock: true},
				}, scriptedPostgresStore(pool, clock), 0)
				if err != nil {
					t.Fatal(err)
				}
				lease, ok, err := broker.Acquire(ctx, Interactive, hold, provider, window)
				if err != nil {
					t.Fatal(err)
				}
				return lease, ok
			}
			release := func(lease Lease) {
				t.Helper()
				if err := lease.Release(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var admitted []time.Time
			send := func(at time.Time, perMinute int) {
				if lease, ok := acquire(at, perMinute); ok {
					admitted = append(admitted, at)
					release(lease)
				}
			}
			joinedAt := start
			if !thirtyFirst {
				joinedAt = start.Add(join)
			}
			for offset := time.Duration(0); offset < end; offset += step {
				at := start.Add(offset)
				switch {
				case thirtyFirst && offset == 0:
					send(at, 30)
				case thirtyFirst:
					// The higher-configured source asks first, so it wins every free slot.
					send(at, 60)
					send(at, 30)
				case offset == join:
					// The 30/min source joins with a refused attempt while the other holds the slot,
					// never calls again, and the holder then releases with its old spacing.
					lease, ok := acquire(at, 60)
					if !ok {
						t.Fatal("the 60/min source did not hold the slot at the join")
					}
					admitted = append(admitted, at)
					if _, joined := acquire(at, 30); joined {
						t.Fatal("a second request was admitted while one was in flight")
					}
					release(lease)
				default:
					send(at, 60)
				}
			}
			worstMinute, worstTen, resumed := 0, 0, 0
			for i, at := range admitted {
				if !at.After(joinedAt) {
					continue
				}
				minute, ten := 0, 0
				for _, earlier := range admitted[:i+1] {
					if at.Sub(earlier) < time.Minute {
						minute++
					}
					if at.Sub(earlier) < 10*time.Second {
						ten++
					}
				}
				worstMinute, worstTen = max(worstMinute, minute), max(worstTen, ten)
				if at.Sub(joinedAt) > time.Minute {
					resumed++
				}
			}
			t.Logf("admissions=%d, after join: worst rolling minute=%d, worst 10s=%d, admitted after join+1m=%d",
				len(admitted), worstMinute, worstTen, resumed)
			if worstMinute > 30 || worstTen > 10 {
				t.Errorf("after the 30/min source joined: rolling minute=%d (max 30), 10s=%d (max 10)", worstMinute, worstTen)
			}
			if resumed == 0 {
				t.Error("no request was admitted again after the join")
			}
			// Refused calls count nothing, on either side of the UTC day change.
			counted := 0
			store := scriptedPostgresStore(pool, clock)
			for _, day := range []time.Time{start, start.Add(end)} {
				used, err := store.Used(ctx, provider, utcDay(day))
				if err != nil {
					t.Fatal(err)
				}
				counted += used
			}
			if counted != len(admitted) {
				t.Errorf("daily ledger=%d, admissions=%d", counted, len(admitted))
			}
		})
	}
}
