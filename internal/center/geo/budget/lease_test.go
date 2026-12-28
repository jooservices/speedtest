package budget

import (
	"context"
	"math"
	"testing"
	"time"
)

// leaseStore records the lease expiry offset Acquire reserves and the interval its release restores.
type leaseStore struct {
	*fakeStore
	databaseClockStore
	held, released time.Duration
}

func (s *leaseStore) joinAllowanceAtDatabaseTime(_ context.Context, _ string, perMinute int) (int, error) {
	return perMinute, nil
}

func (s *leaseStore) reserveAtDatabaseTime(_ context.Context, _ []string, build func(time.Time, map[string]int) []Reservation) (bool, error) {
	for _, reservation := range build(noon, nil) {
		if reservation.LeaseToken != "" {
			s.held = reservation.MinimumInterval
		}
	}
	return true, nil
}

func (s *leaseStore) releaseAtDatabaseTime(_ context.Context, _, _ string, interval time.Duration) error {
	s.released = interval
	return nil
}

func acquireLease(t *testing.T, perMinute int, hold time.Duration) *leaseStore {
	t.Helper()
	store := &leaseStore{fakeStore: newFakeStore()}
	broker, err := New(map[string]Limit{
		testProvider: {DatabaseClock: true},
		"window":     {PerMinute: perMinute, MinuteWindow: true, DatabaseClock: true},
	}, store, 0)
	if err != nil {
		t.Fatal(err)
	}
	lease, allowed, err := broker.Acquire(context.Background(), Interactive, hold, testProvider, "window")
	if err != nil || !allowed {
		t.Fatalf("Acquire = %v, %v", allowed, err)
	}
	if err := lease.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestAcquireLeaseExpirySaturates(t *testing.T) {
	const longest = time.Duration(math.MaxInt64)
	for perMinute, interval := range map[int]time.Duration{
		60: 1010 * time.Millisecond,
		30: 2010 * time.Millisecond,
		1:  60010 * time.Millisecond,
	} {
		for hold, want := range map[time.Duration]time.Duration{
			5 * time.Second:        5*time.Second + interval,
			longest - interval:     longest,
			longest - interval + 1: longest,
			longest:                longest,
		} {
			store := acquireLease(t, perMinute, hold)
			if store.held != want || store.released != interval {
				t.Errorf("%d/min hold %d: held %d released %d, want %d and %d",
					perMinute, hold, store.held, store.released, want, interval)
			}
		}
	}
}
