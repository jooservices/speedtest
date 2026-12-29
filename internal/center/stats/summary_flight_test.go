package stats

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

var flightBase = time.Date(2026, 12, 24, 10, 0, 1, 0, time.UTC)

// do keeps the historical cache behavior fixtures concise while production
// uses doOverview directly. This adapter exists only in tests.
func (f *summaryFlights) do(ctx context.Context, ttl time.Duration, clock func() time.Time, q Query, compute func(context.Context, Query) ([]SummaryComparison, error)) ([]SummaryComparison, error) {
	overview, err := f.doOverview(ctx, ttl, clock, q, func(ctx context.Context, q Query) (Overview, error) {
		items, err := compute(ctx, q)
		return Overview{Items: items}, err
	})
	return overview.Items, err
}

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

func TestSummaryFlightsShareEquivalentSetOrder(t *testing.T) {
	var f summaryFlights
	var calls atomic.Int32
	compute := func(context.Context, Query) ([]SummaryComparison, error) {
		calls.Add(1)
		return []SummaryComparison{{NodeID: "a"}}, nil
	}
	first := relativeQuery(flightBase, time.Hour)
	first.NodesSet, first.NodeIDs = true, []string{"n2", "n1"}
	first.ISPsSet, first.ISPIDs = true, []string{"i2", "i1"}
	second := first
	second.NodeIDs = []string{"n1", "n2"}
	second.ISPIDs = []string{"i1", "i2"}
	for _, q := range []Query{first, second} {
		if _, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("computations = %d, want 1 for equivalent sets", got)
	}
	if !reflect.DeepEqual(first.NodeIDs, []string{"n2", "n1"}) || !reflect.DeepEqual(first.ISPIDs, []string{"i2", "i1"}) {
		t.Fatal("key construction mutated the caller's selected ID order")
	}
}

func TestCanonicalRelativeWindowSharesStepAndKeepsPeriodLengths(t *testing.T) {
	first := relativeQuery(flightBase.Add(100*time.Millisecond), 24*time.Hour)
	second := relativeQuery(flightBase.Add(3900*time.Millisecond), 24*time.Hour)
	a := CanonicalRelativeWindow(first, 5*time.Second)
	b := CanonicalRelativeWindow(second, 5*time.Second)
	if !a.From.Equal(b.From) || !a.To.Equal(b.To) || !a.PreviousFrom.Equal(b.PreviousFrom) || !a.PreviousTo.Equal(b.PreviousTo) {
		t.Fatalf("equivalent relative windows differ: %+v vs %+v", a, b)
	}
	if a.To.Sub(a.From) != first.To.Sub(first.From) || a.PreviousTo.Sub(a.PreviousFrom) != first.PreviousTo.Sub(first.PreviousFrom) {
		t.Fatal("canonicalization changed the requested period length")
	}
	explicit := first
	explicit.Relative = false
	if got := CanonicalRelativeWindow(explicit, 5*time.Second); !reflect.DeepEqual(got, explicit) {
		t.Fatalf("explicit window changed: %+v", got)
	}
}

func flightMetric(v float64) MetricSummary {
	return MetricSummary{N: 4, Mean: number(v), Median: number(v + 1), Min: number(v + 2), Max: number(v + 3), P5: number(v + 4),
		P50: number(v + 5), P95: number(v + 6), P99: number(v + 7), Std: number(v + 8), percentiles: []float64{v, v + 1, v + 2, v + 3}}
}

func flightNode(v float64) NodeSummary {
	return NodeSummary{Count: 9, OK: 8, Failed: 1, IPCount: 2, SuccessRate: number(v), DownPct: number(v + 1), UpPct: number(v + 2), Stability: number(v + 3),
		Down: flightMetric(v + 10), Up: flightMetric(v + 20), Ping: flightMetric(v + 30), Jitter: flightMetric(v + 40), Loss: flightMetric(v + 50)}
}

// scribble overwrites everything a caller could reach through pointers or the percentiles slice.
func scribble(n *NodeSummary) {
	for _, p := range []*float64{n.SuccessRate, n.DownPct, n.UpPct, n.Stability} {
		if p != nil {
			*p = -1
		}
	}
	for _, m := range []*MetricSummary{&n.Down, &n.Up, &n.Ping, &n.Jitter, &n.Loss} {
		for _, p := range []*float64{m.Mean, m.Median, m.Min, m.Max, m.P5, m.P50, m.P95, m.P99, m.Std} {
			if p != nil {
				*p = -1
			}
		}
		for i := range m.percentiles {
			m.percentiles[i] = -1
		}
	}
}

func TestSummaryFlightsIsolateNestedPointersAndPercentiles(t *testing.T) {
	want := func() []SummaryComparison {
		return []SummaryComparison{
			{NodeID: "a", Current: flightNode(1), Previous: flightNode(100)},
			{NodeID: "nil"},
			{NodeID: "empty", Current: NodeSummary{Down: MetricSummary{percentiles: []float64{}}}},
		}
	}
	var f summaryFlights
	var calls atomic.Int32
	compute := func(context.Context, Query) ([]SummaryComparison, error) {
		calls.Add(1)
		return want(), nil
	}
	q := relativeQuery(flightBase, time.Hour)
	first, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute)
	if err != nil {
		t.Fatal(err)
	}
	for i := range first {
		scribble(&first[i].Current)
		scribble(&first[i].Previous)
	}
	second, err := f.do(context.Background(), 5*time.Second, fixedClock, q, compute)
	if err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("computations = %d, want 1 (second lookup must hit the cache)", n)
	}
	if !reflect.DeepEqual(second, want()) {
		t.Fatalf("cached result changed by a caller mutation:\n got %+v\nwant %+v", second, want())
	}
	if second[0].Current.Down.Mean == first[0].Current.Down.Mean || &second[0].Current.Down.percentiles[0] == &first[0].Current.Down.percentiles[0] {
		t.Fatal("callers share nested storage")
	}
}

func TestSummaryFlightsIsolateFleetMetrics(t *testing.T) {
	var flights summaryFlights
	q := relativeQuery(flightBase, time.Hour)
	compute := func(context.Context, Query) (Overview, error) {
		return Overview{Items: []SummaryComparison{}, Current: FleetMetrics{Ping: number(10), IPChanges: 1}, Previous: FleetMetrics{Ping: number(20), IPChanges: 2}}, nil
	}
	first, err := flights.doOverview(context.Background(), 5*time.Second, fixedClock, q, compute)
	if err != nil {
		t.Fatal(err)
	}
	*first.Current.Ping = -1
	*first.Previous.Ping = -1
	second, err := flights.doOverview(context.Background(), 5*time.Second, fixedClock, q, compute)
	if err != nil || second.Items == nil || *second.Current.Ping != 10 || *second.Previous.Ping != 20 || second.Current.IPChanges != 1 || second.Previous.IPChanges != 2 {
		t.Fatalf("cached fleet metrics share caller storage: %+v err=%v", second, err)
	}
}

func BenchmarkCloneSummaries(b *testing.B) {
	items := make([]SummaryComparison, 100)
	for i := range items {
		items[i] = SummaryComparison{NodeID: "a", Current: flightNode(1), Previous: flightNode(2)}
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cloneSummaries(items)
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

func seedCompletedOverview(f *summaryFlights, ttl time.Duration, now time.Time, q Query, items []SummaryComparison) {
	key := summaryKey(CanonicalRelativeWindow(q, ttl), ttl)
	done := make(chan struct{})
	close(done)
	f.mu.Lock()
	if f.entries == nil {
		f.entries = map[string]*summaryFlight{}
	}
	f.entries[key] = &summaryFlight{
		done:     done,
		overview: Overview{Items: cloneSummaries(items), Current: FleetMetrics{Ping: number(12), IPChanges: 1}},
		expires:  now.Add(ttl),
	}
	f.mu.Unlock()
}

func TestSummaryReusesCompletedOverviewWithoutExtendingTTL(t *testing.T) {
	now := flightBase
	clock := func() time.Time { return now }
	ttl := 5 * time.Second
	db := &flightDB{}
	s := &Store{DB: db, SummaryTTL: ttl, Now: clock}

	qOverview := relativeQuery(flightBase.Add(100*time.Millisecond), 7*24*time.Hour)
	qSummary := relativeQuery(flightBase.Add(3900*time.Millisecond), 7*24*time.Hour)
	want := []SummaryComparison{{NodeID: "n1", Current: flightNode(1), Previous: flightNode(10)}}
	seedCompletedOverview(&s.overviews, ttl, now, qOverview, want)

	// Advance inside Overview TTL; Summary must reuse Overview without hitting DB.
	now = now.Add(4 * time.Second)
	got, err := s.Summary(context.Background(), qSummary)
	if err != nil {
		t.Fatalf("Summary fallback err = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Summary fallback got %+v, want %+v", got, want)
	}
	if n := db.calls.Load(); n != 0 {
		t.Fatalf("db calls = %d, want 0 on Overview fallback hit", n)
	}

	// Mutating the returned slice and nested pointers must not affect cached Overview.
	scribble(&got[0].Current)
	scribble(&got[0].Previous)
	got[0].NodeID = "mutated"
	again, err := s.Summary(context.Background(), qSummary)
	if err != nil || !reflect.DeepEqual(again, want) {
		t.Fatalf("fallback mutated cached Overview: %+v err=%v", again, err)
	}

	// Reused result must NOT populate s.summaries or start a new Summary TTL.
	s.summaries.mu.Lock()
	summaryEntries := len(s.summaries.entries)
	s.summaries.mu.Unlock()
	if summaryEntries != 0 {
		t.Fatalf("summaries entries = %d, want 0 (fallback must not insert into Summary cache)", summaryEntries)
	}

	// At exact Overview expiry boundary, fallback must miss, clean up stale Overview, and hit DB.
	now = flightBase.Add(ttl)
	if _, err := s.Summary(context.Background(), qSummary); err == nil {
		t.Fatal("expected db error after Overview expiry")
	}
	if n := db.calls.Load(); n != 1 {
		t.Fatalf("db calls = %d, want 1 at Overview expiry boundary", n)
	}
	s.overviews.mu.Lock()
	overviewEntries := len(s.overviews.entries)
	s.overviews.mu.Unlock()
	if overviewEntries != 0 {
		t.Fatalf("overviews entries = %d, want 0 after stale cleanup", overviewEntries)
	}
}

func TestSummaryFallbackSkipsUnreadyOverviewEntries(t *testing.T) {
	now := flightBase
	clock := func() time.Time { return now }
	ttl := 5 * time.Second
	q := relativeQuery(flightBase, 7*24*time.Hour)
	key := summaryKey(CanonicalRelativeWindow(q, ttl), ttl)
	closedDone := func() chan struct{} {
		ch := make(chan struct{})
		close(ch)
		return ch
	}

	cases := []struct {
		name  string
		entry *summaryFlight
	}{
		{"cold overview", nil},
		{"in-flight overview", &summaryFlight{done: make(chan struct{}), cancel: func() {}}},
		{"open done with published expiry and value", &summaryFlight{
			done:     make(chan struct{}),
			cancel:   func() {},
			overview: Overview{Items: []SummaryComparison{{NodeID: "unpublished"}}},
			expires:  now.Add(ttl),
		}},
		{"failed overview", &summaryFlight{done: closedDone(), err: errors.New("overview failed"), expires: now.Add(ttl)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := &flightDB{}
			s := &Store{DB: db, SummaryTTL: ttl, Now: clock}
			if tc.entry != nil {
				s.overviews.entries = map[string]*summaryFlight{key: tc.entry}
			}
			if _, err := s.Summary(context.Background(), q); err == nil {
				t.Fatalf("%s: expected db error without waiting or reusing entry", tc.name)
			}
			if n := db.calls.Load(); n != 1 {
				t.Fatalf("%s: db calls = %d, want 1", tc.name, n)
			}
		})
	}
}

func TestSummaryOverviewFallbackIsOneWay(t *testing.T) {
	now := flightBase
	clock := func() time.Time { return now }
	ttl := 5 * time.Second
	base := relativeQuery(flightBase, 7*24*time.Hour)

	// One-way: warm Summary cache must NEVER satisfy SummaryOverview.
	sOneWay := &Store{DB: &flightDB{}, SummaryTTL: ttl, Now: clock}
	seedCompletedOverview(&sOneWay.summaries, ttl, now, base, []SummaryComparison{{NodeID: "from-summary"}})
	if _, err := sOneWay.SummaryOverview(context.Background(), base); err == nil {
		t.Fatal("expected db error: SummaryOverview must never reuse Summary cache")
	}
	if n := sOneWay.DB.(*flightDB).calls.Load(); n != 1 {
		t.Fatalf("SummaryOverview db calls = %d, want 1", n)
	}

	// Normal Summary cache hit takes precedence over Overview cache.
	sHit := &Store{DB: &flightDB{}, SummaryTTL: ttl, Now: clock}
	seedCompletedOverview(&sHit.summaries, ttl, now, base, []SummaryComparison{{NodeID: "from-summary"}})
	seedCompletedOverview(&sHit.overviews, ttl, now, base, []SummaryComparison{{NodeID: "from-overview"}})
	got, err := sHit.Summary(context.Background(), base)
	if err != nil || len(got) != 1 || got[0].NodeID != "from-summary" {
		t.Fatalf("Summary hit = %+v err=%v, want from-summary", got, err)
	}

	// Cancelled context on Summary miss does not return a fallback hit.
	sCancel := &Store{DB: &flightDB{}, SummaryTTL: ttl, Now: clock}
	seedCompletedOverview(&sCancel.overviews, ttl, now, base, []SummaryComparison{{NodeID: "from-overview"}})
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sCancel.Summary(cctx, base); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Summary fallback err = %v, want context.Canceled", err)
	}
}

func TestSummaryOverviewFallbackIsScopeGated(t *testing.T) {
	now := flightBase
	clock := func() time.Time { return now }
	ttl := 5 * time.Second
	base := relativeQuery(flightBase, 7*24*time.Hour)

	// Key differences and non-default scopes must bypass Overview fallback.
	variants := []struct {
		name string
		q    Query
	}{
		{"engine filter", func() Query { q := base; q.Engine = "ookla"; return q }()},
		{"isp filter", func() Query { q := base; q.ISP = "Example ISP"; return q }()},
		{"isp id filter", func() Query { q := base; q.ISPsSet, q.ISPIDs = true, []string{"i1"}; return q }()},
		{"selected nodes", func() Query { q := base; q.NodesSet, q.NodeIDs = true, []string{"n1"}; return q }()},
		{"different window length", relativeQuery(flightBase, 6*24*time.Hour)},
		{"different ttl step", relativeQuery(flightBase.Add(ttl), 7*24*time.Hour)},
		{"explicit window", func() Query { q := base; q.Relative = false; return q }()},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			db := &flightDB{}
			s := &Store{DB: db, SummaryTTL: ttl, Now: clock}
			seedCompletedOverview(&s.overviews, ttl, now, base, []SummaryComparison{{NodeID: "from-overview"}})
			// Also seed the exact variant key in overviews for scoped variants to prove scope gating.
			if tc.q.Relative && !tc.q.overviewInlinesSelectedNodes() {
				seedCompletedOverview(&s.overviews, ttl, now, tc.q, []SummaryComparison{{NodeID: "scoped-overview"}})
			}
			if _, err := s.Summary(context.Background(), tc.q); err == nil {
				t.Fatalf("%s: expected db error (must bypass Overview fallback)", tc.name)
			}
			if n := db.calls.Load(); n != 1 {
				t.Fatalf("%s: db calls = %d, want 1", tc.name, n)
			}
		})
	}
}

func TestSummaryFlightsBoundSequentialCompletedEntriesAtFixedClock(t *testing.T) {
	const cacheCap = 64
	var f summaryFlights
	compute := func(context.Context, Query) (Overview, error) {
		return Overview{Items: []SummaryComparison{}}, nil
	}
	for i := range cacheCap + 1 {
		q := relativeQuery(flightBase, time.Duration(i+1)*time.Minute)
		if _, err := f.doOverview(context.Background(), 5*time.Second, fixedClock, q, compute); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	got := len(f.entries)
	f.mu.Unlock()
	if got > cacheCap {
		t.Fatalf("sequential completed entries = %d, want <= %d", got, cacheCap)
	}
}

func summaryMixedOrder(total int) []int {
	order := make([]int, 0, total)
	order = append(order, 0, 1)
	for i := total - 1; i >= 2; i-- {
		order = append(order, i)
	}
	return order
}

func assertSummaryDrainResults(t *testing.T, queries []Query, results []Overview, errs []error) {
	t.Helper()
	for i := range queries {
		want := queries[i].To.Sub(queries[i].From).String()
		if errs[i] != nil || len(results[i].Items) != 1 || results[i].Items[0].NodeID != want {
			t.Fatalf("flight %d got %+v err=%v, want node %s", i, results[i], errs[i], want)
		}
	}
}

func assertSummaryEntryCount(t *testing.T, f *summaryFlights, want int, label string) {
	t.Helper()
	f.mu.Lock()
	got := len(f.entries)
	f.mu.Unlock()
	if got != want {
		t.Fatalf("%s entries = %d, want %d", label, got, want)
	}
}

func TestSummaryFlightsPruneAfterConcurrentCompletions(t *testing.T) {
	const cacheCap = 64
	const total = cacheCap + 1
	started := make(chan struct{}, total)
	release := make([]chan struct{}, total)
	queries := make([]Query, total)
	for i := range total {
		release[i] = make(chan struct{})
		queries[i] = relativeQuery(flightBase, time.Duration(i+1)*time.Minute)
	}

	compute := func(_ context.Context, q Query) (Overview, error) {
		idx := int(q.To.Sub(q.From)/time.Minute) - 1
		started <- struct{}{}
		<-release[idx]
		return Overview{Items: []SummaryComparison{{NodeID: q.To.Sub(q.From).String()}}}, nil
	}

	var f summaryFlights
	var wg sync.WaitGroup
	errs := make([]error, total)
	results := make([]Overview, total)
	for i := range total {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = f.doOverview(context.Background(), time.Minute, fixedClock, queries[idx], compute)
		}(i)
	}
	for range total {
		<-started
	}
	assertSummaryEntryCount(t, &f, total, "active")

	order := summaryMixedOrder(total)
	for _, idx := range order {
		close(release[idx])
		waitForSummaryPublished(t, &f, summaryKey(queries[idx], time.Minute))
	}
	wg.Wait()

	assertSummaryDrainResults(t, queries, results, errs)
	f.mu.Lock()
	got := len(f.entries)
	_, hasLast := f.entries[summaryKey(queries[order[len(order)-1]], time.Minute)]
	f.mu.Unlock()
	if got > cacheCap || !hasLast {
		t.Fatalf("completed entries = %d (want <= %d), hasLast=%v", got, cacheCap, hasLast)
	}
}

func TestSummaryFlightsSweepExpiredOnCompletion(t *testing.T) {
	const cacheCap = 64
	var f summaryFlights
	now := flightBase
	clock := func() time.Time { return now }
	ttl := 5 * time.Second
	compute := func(context.Context, Query) (Overview, error) {
		return Overview{Items: []SummaryComparison{}}, nil
	}
	for i := range cacheCap {
		q := relativeQuery(flightBase, time.Duration(i+1)*time.Minute)
		if _, err := f.doOverview(context.Background(), ttl, clock, q, compute); err != nil {
			t.Fatal(err)
		}
	}
	// Advance clock synchronously before launching the next flight so the
	// caller-captured timestamp sweeps expired entries without reading clock asynchronously.
	now = now.Add(ttl)
	lateQuery := relativeQuery(flightBase, 99*time.Minute)
	if _, err := f.doOverview(context.Background(), ttl, clock, lateQuery, compute); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	got := len(f.entries)
	_, hasLate := f.entries[summaryKey(lateQuery, ttl)]
	f.mu.Unlock()
	if got != 1 || !hasLate {
		t.Fatalf("after expiry sweep: len=%d hasLate=%v, want len=1 hasLate=true", got, hasLate)
	}
}

func waitForSummaryPublished(t *testing.T, f *summaryFlights, key string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		e := f.entries[key]
		done := e != nil && !e.expires.IsZero()
		f.mu.Unlock()
		if done {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("summary entry %q never published", key)
}
