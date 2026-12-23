package stats

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

var flightBase = time.Date(2026, 12, 24, 10, 0, 1, 0, time.UTC)

func fixedClock() time.Time { return flightBase }

func relativeQuery(to time.Time, d time.Duration) Query {
	from := to.Add(-d)
	return Query{From: from, To: to, PreviousFrom: from.Add(-d), PreviousTo: from, Relative: true}
}

func TestSummaryFlightsShareEquivalentRelativeWindow(t *testing.T) {
	var f summaryFlights
	var calls atomic.Int32
	compute := func(context.Context, Query) ([]SummaryComparison, error) {
		calls.Add(1)
		return []SummaryComparison{{NodeID: "a"}}, nil
	}
	var wg sync.WaitGroup
	got := make([][]SummaryComparison, 2)
	for i, to := range []time.Time{flightBase.Add(100 * time.Millisecond), flightBase.Add(3900 * time.Millisecond)} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := f.do(context.Background(), 5*time.Second, fixedClock, relativeQuery(to, 24*time.Hour), compute)
			if err != nil {
				t.Error(err)
			}
			got[i] = items
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("computations = %d, want 1", n)
	}
	if len(got[0]) != 1 || len(got[1]) != 1 {
		t.Fatalf("results = %v, want one item each", got)
	}
	got[0][0].NodeID = "mutated"
	if got[1][0].NodeID != "a" {
		t.Fatal("callers share one result slice")
	}
}

func TestSummaryFlightsKeepEmptyResultNonNil(t *testing.T) {
	var f summaryFlights
	compute := func(context.Context, Query) ([]SummaryComparison, error) { return []SummaryComparison{}, nil }
	q := relativeQuery(flightBase, time.Hour)
	for i := 0; i < 2; i++ {
		items, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute)
		if err != nil || items == nil {
			t.Fatalf("call %d: items=%v err=%v, want empty non-nil", i, items, err)
		}
	}
}

func TestSummaryFlightsKeepDistinctWorkSeparate(t *testing.T) {
	var f summaryFlights
	var calls atomic.Int32
	compute := func(context.Context, Query) ([]SummaryComparison, error) {
		calls.Add(1)
		return []SummaryComparison{}, nil
	}
	q := relativeQuery(flightBase, 24*time.Hour)
	variants := []Query{q}
	vary := func(m func(*Query)) {
		c := q
		m(&c)
		variants = append(variants, c)
	}
	vary(func(c *Query) { c.Engine = "ookla" })
	vary(func(c *Query) { c.ISP = "Example ISP" })
	vary(func(c *Query) { c.NodesSet, c.NodeIDs = true, []string{"n1"} })
	vary(func(c *Query) { c.ISPsSet, c.ISPIDs = true, []string{"i1"} })
	vary(func(c *Query) { *c = relativeQuery(flightBase, 6*time.Hour) })
	vary(func(c *Query) { *c = relativeQuery(flightBase.Add(5*time.Second), 24*time.Hour) })
	for _, v := range variants {
		if _, err := f.do(context.Background(), 5*time.Second, fixedClock, v, compute); err != nil {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != int32(len(variants)) {
		t.Fatalf("computations = %d, want %d", n, len(variants))
	}
}

func TestSummaryFlightsDoNotCacheErrors(t *testing.T) {
	var f summaryFlights
	boom := errors.New("boom")
	var calls atomic.Int32
	compute := func(context.Context, Query) ([]SummaryComparison, error) {
		if calls.Add(1) == 1 {
			return nil, boom
		}
		return []SummaryComparison{}, nil
	}
	q := relativeQuery(flightBase, time.Hour)
	if _, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute); !errors.Is(err, boom) {
		t.Fatalf("first err = %v, want boom", err)
	}
	if _, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute); err != nil {
		t.Fatalf("second err = %v, want recomputed success", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("computations = %d, want 2", n)
	}
}

func TestSummaryFlightsExpireAfterTTL(t *testing.T) {
	var f summaryFlights
	now := flightBase
	clock := func() time.Time { return now }
	var calls atomic.Int32
	compute := func(context.Context, Query) ([]SummaryComparison, error) {
		calls.Add(1)
		return []SummaryComparison{}, nil
	}
	q := relativeQuery(flightBase, time.Hour)
	if _, err := f.do(context.Background(), 5*time.Second, clock, q, compute); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Second)
	if _, err := f.do(context.Background(), 5*time.Second, clock, q, compute); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("computations = %d, want 2 after TTL", n)
	}
}

func waitForWaiters(t *testing.T, f *summaryFlights, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		count := 0
		for _, e := range f.entries {
			count = e.waiters
		}
		f.mu.Unlock()
		if count == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("waiters never reached %d", n)
}

func TestSummaryFlightsCancelSoleWaiterStopsQuery(t *testing.T) {
	var f summaryFlights
	started := make(chan struct{})
	stopped := make(chan error, 1)
	compute := func(ctx context.Context, q Query) ([]SummaryComparison, error) {
		close(started)
		<-ctx.Done()
		stopped <- ctx.Err()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	if _, err := f.do(ctx, 5*time.Second, fixedClock, relativeQuery(flightBase, time.Hour), compute); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("computation ctx err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("computation was not cancelled with its only waiter")
	}
	f.mu.Lock()
	left := len(f.entries)
	f.mu.Unlock()
	if left != 0 {
		t.Fatalf("entries = %d, want cancelled flight dropped", left)
	}
}

func TestSummaryFlightsCancelOneWaiterKeepsOthers(t *testing.T) {
	var f summaryFlights
	started := make(chan struct{})
	release := make(chan struct{})
	compute := func(ctx context.Context, q Query) ([]SummaryComparison, error) {
		close(started)
		select {
		case <-release:
			return []SummaryComparison{{NodeID: "a"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	q := relativeQuery(flightBase, time.Hour)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	errs1 := make(chan error, 1)
	go func() {
		_, err := f.do(ctx1, 5*time.Second, fixedClock, q, compute)
		errs1 <- err
	}()
	<-started
	type result struct {
		items []SummaryComparison
		err   error
	}
	res2 := make(chan result, 1)
	go func() {
		items, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute)
		res2 <- result{items, err}
	}()
	waitForWaiters(t, &f, 2)
	cancel1()
	if err := <-errs1; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v", err)
	}
	close(release)
	r := <-res2
	if r.err != nil || len(r.items) != 1 || r.items[0].NodeID != "a" {
		t.Fatalf("remaining waiter = %+v, want shared result", r)
	}
}

type flightDB struct{ calls atomic.Int32 }

func (d *flightDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	d.calls.Add(1)
	return nil, errors.New("db down")
}

func (d *flightDB) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func TestSummaryExplicitWindowBypassesSharing(t *testing.T) {
	db := &flightDB{}
	s := &Store{DB: db, SummaryTTL: 5 * time.Second}
	q := relativeQuery(time.Now().UTC(), time.Hour)
	q.Relative = false
	for i := 0; i < 2; i++ {
		if _, err := s.Summary(context.Background(), q); err == nil {
			t.Fatal("expected db error")
		}
	}
	if n := db.calls.Load(); n != 2 {
		t.Fatalf("db calls = %d, want 2", n)
	}
	if s.summaries.entries != nil {
		t.Fatal("explicit window entered summary sharing")
	}
}

func TestSummaryRelativeFailureKeepsErrorAndIsNotCached(t *testing.T) {
	db := &flightDB{}
	s := &Store{DB: db, SummaryTTL: 5 * time.Second}
	q := relativeQuery(time.Now().UTC(), time.Hour)
	for i := 0; i < 2; i++ {
		_, err := s.Summary(context.Background(), q)
		if err == nil || !strings.HasPrefix(err.Error(), "query statistics summary: db down") {
			t.Fatalf("call %d err = %v, want wrapped db error", i, err)
		}
	}
	if n := db.calls.Load(); n != 2 {
		t.Fatalf("db calls = %d, want 2 (errors not cached)", n)
	}
	s.summaries.mu.Lock()
	left := len(s.summaries.entries)
	s.summaries.mu.Unlock()
	if left != 0 {
		t.Fatalf("entries = %d, want failed flights dropped", left)
	}
}
