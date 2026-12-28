//go:build integration

package budget

import (
	"context"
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

// A peer lowers the shared floor between this source's join and its reservation. The reservation must use the
// floor persisted under its own lock, so no request leaves at the stale higher rate.
func TestAllowanceLoweredBetweenJoinAndReserveBindsTheReservationIntegration(t *testing.T) {
	const provider, window = "freeipapi", "freeipapi-window"
	const hold = 5 * time.Second
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	start := time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)
	limits := func(perMinute int) map[string]Limit {
		return map[string]Limit{
			provider: {PerMinute: perMinute, DatabaseClock: true},
			window:   {PerMinute: perMinute, MinuteWindow: true, DatabaseClock: true},
		}
	}
	// pausedStore runs between the committed join and the reservation of its own source.
	paused := &joinPauseStore{PostgresStore: scriptedPostgresStore(pool, clock)}
	slow, err := New(limits(60), paused, 0)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := New(limits(1), scriptedPostgresStore(pool, clock), 0)
	if err != nil {
		t.Fatal(err)
	}
	clock.set(start)
	paused.after = func() {
		// The peer joins at 1/min and the one-minute block it sets is then over, as after a long pause.
		if _, err := scriptedPostgresStore(pool, clock).joinAllowanceAtDatabaseTime(ctx, window, 1); err != nil {
			t.Error(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE geo_provider_usage SET blocked_until=NULL WHERE provider=$1`, window); err != nil {
			t.Error(err)
		}
	}
	lease, ok, err := slow.Acquire(ctx, Interactive, hold, provider, window)
	if err != nil || !ok {
		t.Fatalf("the slow source's first admission = (%v, %v)", ok, err)
	}
	// Its completion spacing is the lowered floor's 60.01s, not the stale 1.01s.
	clock.set(start.Add(time.Second))
	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Duration{2 * time.Second, 30 * time.Second, 60*time.Second + time.Second} {
		clock.set(start.Add(at))
		if ok, err := peer.AllowTogether(ctx, Interactive, provider, window); err != nil || ok {
			t.Fatalf("a request at +%s ran after the floor fell to 1/min: (%v, %v)", at, ok, err)
		}
	}
	clock.set(start.Add(61100 * time.Millisecond))
	if ok, err := peer.AllowTogether(ctx, Interactive, provider, window); err != nil || !ok {
		t.Fatalf("the next 1/min admission was refused: (%v, %v)", ok, err)
	}
	// The join stayed committed and counted: another higher-configured source still sees the 1/min floor.
	if got, err := scriptedPostgresStore(pool, clock).joinAllowanceAtDatabaseTime(ctx, window, 60); err != nil || got != 1 {
		t.Fatalf("persisted allowance = (%d, %v), want 1", got, err)
	}
	// The ordinary daily cap still counts every admission.
	if used, err := scriptedPostgresStore(pool, clock).usedAtDatabaseTime(ctx, provider); err != nil || used != 2 {
		t.Fatalf("daily count = (%d, %v), want 2", used, err)
	}
}

// A peer lowers the shared floor while a lease taken at the higher rate is in flight. The completion must restart
// the pacing at the spacing of the floor persisted at release, not the spacing captured at admission.
func TestReleaseAfterAllowanceLoweredDuringLeaseUsesTheLowerSpacingIntegration(t *testing.T) {
	const provider, window = "freeipapi", "freeipapi-window"
	const hold = 5 * time.Second
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	start := time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)
	broker := func(perMinute int) *Broker {
		t.Helper()
		b, err := New(map[string]Limit{
			provider: {PerMinute: perMinute, DatabaseClock: true},
			window:   {PerMinute: perMinute, MinuteWindow: true, DatabaseClock: true},
		}, scriptedPostgresStore(pool, clock), 0)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	a, b := broker(60), broker(1)
	clock.set(start)
	leaseA, ok, err := a.Acquire(ctx, Interactive, hold, provider, window)
	if err != nil || !ok {
		t.Fatalf("A's admission at 60/min = (%v, %v)", ok, err)
	}
	// B joins at 1/min while A's request is in flight; that blocks the window for one minute.
	clock.set(start.Add(time.Second))
	if got, err := scriptedPostgresStore(pool, clock).joinAllowanceAtDatabaseTime(ctx, window, 1); err != nil || got != 1 {
		t.Fatalf("B's join = (%d, %v), want 1", got, err)
	}
	// A completes after the one-minute drain; its captured spacing is the stale 1.01s.
	released := start.Add(62 * time.Second)
	clock.set(released)
	if err := leaseA.Release(ctx); err != nil {
		t.Fatal(err)
	}
	lowered := released.Add(60*time.Second + 10*time.Millisecond)
	for _, at := range []time.Time{released.Add(1010 * time.Millisecond), released.Add(30 * time.Second), lowered.Add(-time.Millisecond)} {
		clock.set(at)
		if ok, err := b.AllowTogether(ctx, Interactive, provider, window); err != nil || ok {
			t.Fatalf("B was admitted at +%s after A's release, inside the 1/min spacing: (%v, %v)", at.Sub(released), ok, err)
		}
	}
	clock.set(lowered)
	if ok, err := b.AllowTogether(ctx, Interactive, provider, window); err != nil || !ok {
		t.Fatalf("B at the end of the lowered spacing = (%v, %v), want admitted", ok, err)
	}
	// A's lease was already ended by its release and B holds none: a repeated stale release changes nothing.
	var before, after time.Time
	read := func(dst *time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT next_request_at FROM geo_provider_usage WHERE provider=$1`, window).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	read(&before)
	clock.set(lowered.Add(time.Second))
	if err := leaseA.Release(ctx); err != nil {
		t.Fatal(err)
	}
	read(&after)
	if !after.Equal(before) {
		t.Fatalf("a stale release moved next_request_at from %s to %s", before, after)
	}
	if used, err := scriptedPostgresStore(pool, clock).usedAtDatabaseTime(ctx, provider); err != nil || used != 2 {
		t.Fatalf("daily count = (%d, %v), want 2", used, err)
	}
}

// A refused admission keeps the join it already committed.
func TestRefusedAdmissionKeepsTheCommittedJoinIntegration(t *testing.T) {
	const provider, window = "freeipapi", "freeipapi-window"
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	clock.set(time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC))
	store := scriptedPostgresStore(pool, clock)
	if _, err := pool.Exec(ctx, `INSERT INTO geo_provider_usage(provider,day,blocked_until) VALUES($1,$2::date,$3)`,
		provider, utcDay(time.Date(2026, time.December, 24, 0, 0, 0, 0, time.UTC)), time.Date(2026, time.December, 24, 13, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	broker, err := New(map[string]Limit{
		provider: {PerMinute: 20, DatabaseClock: true},
		window:   {PerMinute: 20, MinuteWindow: true, DatabaseClock: true},
	}, store, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := broker.AllowTogether(ctx, Interactive, provider, window); err != nil || ok {
		t.Fatalf("a cooled-down provider admitted: (%v, %v)", ok, err)
	}
	if got, err := store.joinAllowanceAtDatabaseTime(ctx, window, 60); err != nil || got != 20 {
		t.Fatalf("persisted allowance = (%d, %v), want 20", got, err)
	}
}

type joinPauseStore struct {
	*PostgresStore
	after func()
}

func (s *joinPauseStore) joinAllowanceAtDatabaseTime(ctx context.Context, provider string, perMinute int) (int, error) {
	allowance, err := s.PostgresStore.joinAllowanceAtDatabaseTime(ctx, provider, perMinute)
	if err == nil && s.after != nil {
		s.after()
	}
	return allowance, err
}
