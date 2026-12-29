package dashboard

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/stats"
)

type countingSource struct {
	calls atomic.Int32
	err   error
	gate  chan struct{}
}

func (s *countingSource) Snapshot(context.Context, stats.Query) (Snapshot, error) {
	s.calls.Add(1)
	if s.gate != nil {
		<-s.gate
	}
	return Snapshot{OpenAlertCount: 7}, s.err
}

func (*countingSource) Series(context.Context, stats.Query, bool, int) ([]stats.Series, error) {
	return nil, nil
}

func TestCachedSharesConcurrentAndRepeatedRequests(t *testing.T) {
	src := &countingSource{gate: make(chan struct{})}
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	c := &Cached{Source: src, TTL: 5 * time.Second, Now: func() time.Time { return now }}
	q := stats.Query{From: now.Add(-time.Hour), To: now}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, err := c.Snapshot(t.Context(), q); err != nil || s.OpenAlertCount != 7 {
				t.Error("bad snapshot", err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(src.gate)
	wg.Wait()
	if _, err := c.Snapshot(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("computed %d times, want 1", n)
	}
	now = now.Add(6 * time.Second)
	if _, err := c.Snapshot(t.Context(), stats.Query{From: now.Add(-time.Hour), To: now}); err != nil {
		t.Fatal(err)
	}
	if n := src.calls.Load(); n != 2 {
		t.Fatalf("expected a refresh after the TTL, got %d", n)
	}
}

func TestCachedDoesNotKeepFailures(t *testing.T) {
	src := &countingSource{err: errors.New("db down")}
	c := &Cached{Source: src, TTL: time.Minute}
	q := stats.Query{}
	for range 2 {
		if _, err := c.Snapshot(t.Context(), q); err == nil {
			t.Fatal("want error")
		}
	}
	if src.calls.Load() != 2 {
		t.Fatal("failures must not be cached")
	}
}

func TestCachedWithoutTTLPassesThrough(t *testing.T) {
	src := &countingSource{}
	c := &Cached{Source: src}
	for range 2 {
		_, _ = c.Snapshot(t.Context(), stats.Query{})
	}
	if src.calls.Load() != 2 {
		t.Fatal("no caching expected")
	}
}

type seriesSource struct {
	countingSource
	ctx     context.Context
	query   stats.Query
	percent bool
	limit   int
}

func (s *seriesSource) Series(ctx context.Context, q stats.Query, percent bool, limit int) ([]stats.Series, error) {
	s.ctx, s.query, s.percent, s.limit = ctx, q, percent, limit
	return []stats.Series{{Name: "fixture series"}}, s.err
}
func TestCachedSeriesPassesThrough(t *testing.T) {
	expected := errors.New("series unavailable")
	src := &seriesSource{countingSource: countingSource{err: expected}}
	c := &Cached{Source: src, TTL: time.Hour}
	q := stats.Query{Timezone: "UTC", Bucket: "hour"}
	ctx := t.Context()
	got, err := c.Series(ctx, q, true, 17)
	if !errors.Is(err, expected) || len(got) != 1 || got[0].Name != "fixture series" || src.ctx != ctx || src.query.Timezone != q.Timezone || src.query.Bucket != q.Bucket || !src.percent || src.limit != 17 {
		t.Fatalf("series forwarding result=%v err=%v source=%+v", got, err, src)
	}
}

func TestCachedCancelledWaiterDoesNotCancelComputation(t *testing.T) {
	src := &countingSource{gate: make(chan struct{})}
	c := &Cached{Source: src, TTL: time.Minute}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Snapshot(ctx, stats.Query{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v", err)
	}
	close(src.gate)
	got, err := c.Snapshot(t.Context(), stats.Query{})
	if err != nil || got.OpenAlertCount != 7 || src.calls.Load() != 1 {
		t.Fatalf("shared computation: %+v %v calls=%d", got, err, src.calls.Load())
	}
}

func TestCachePrunesExpiredWindowsAndRefreshesSameKey(t *testing.T) {
	now := time.Now()
	src := &countingSource{}
	c := &Cached{Source: src, TTL: time.Minute, Now: func() time.Time { return now }, entries: map[string]*entry{}}
	for i := range 65 {
		c.entries[time.Unix(int64(i), 0).String()] = &entry{expires: now.Add(-time.Second)}
	}
	q := stats.Query{}
	if _, err := c.Snapshot(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if len(c.entries) != 1 {
		t.Fatalf("expired entries retained: %d", len(c.entries))
	}
	now = now.Add(2 * time.Minute)
	if _, err := c.Snapshot(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if src.calls.Load() != 2 {
		t.Fatal("same-key expiration did not refresh")
	}
}

func TestCacheKeysSeparateEngines(t *testing.T) {
	c := &Cached{TTL: time.Minute}
	q := stats.Query{}
	primary := c.key(q)
	q.Engine = "ookla"
	ookla := c.key(q)
	q.Engine = "librespeed"
	if libre := c.key(q); libre == primary || libre == ookla || primary == ookla {
		t.Fatal("engine filters share a cache key")
	}
}

func TestCacheKeysKeepExplicitWindowsExact(t *testing.T) {
	c := &Cached{TTL: 5 * time.Second}
	to := time.Date(2026, 11, 3, 12, 0, 1, 0, time.UTC)
	a := stats.Query{From: to.Add(-time.Hour), To: to, PreviousFrom: to.Add(-2 * time.Hour), PreviousTo: to.Add(-time.Hour)}
	b := a
	b.To = b.To.Add(time.Second) // Same 5-second bucket, distinct explicit result set.
	if c.key(a) == c.key(b) {
		t.Fatal("distinct explicit windows share cached dashboard snapshot")
	}
	b = a
	b.Relative = true
	if c.key(a) == c.key(b) {
		t.Fatal("relative and explicit windows share cached dashboard snapshot")
	}
}

func TestCachedSharesRelativeWindowsWithinOneTTLStep(t *testing.T) {
	to := time.Date(2026, 11, 3, 12, 0, 1, 0, time.UTC)
	a := stats.Query{From: to.Add(-time.Hour), To: to, PreviousFrom: to.Add(-2 * time.Hour), PreviousTo: to.Add(-time.Hour), Relative: true}
	b := a
	b.From = b.From.Add(time.Second)
	b.To = b.To.Add(time.Second)
	b.PreviousFrom = b.PreviousFrom.Add(time.Second)
	b.PreviousTo = b.PreviousTo.Add(time.Second)
	source := &countingSource{}
	cache := &Cached{Source: source, TTL: 5 * time.Second, Now: func() time.Time { return to }}
	for _, q := range []stats.Query{a, b} {
		if _, err := cache.Snapshot(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if source.calls.Load() != 1 {
		t.Fatalf("same-step relative windows computed %d times", source.calls.Load())
	}
}

func TestCachedBoundsCompletedExplicitWindows(t *testing.T) {
	to := time.Date(2026, 11, 3, 12, 0, 1, 0, time.UTC)
	source := &countingSource{}
	cache := &Cached{Source: source, TTL: 5 * time.Second, Now: func() time.Time { return to }}
	for i := range 80 {
		end := to.Add(time.Duration(i) * time.Millisecond)
		if _, err := cache.Snapshot(t.Context(), stats.Query{From: end.Add(-time.Hour), To: end}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(cache.entries); got > 64 {
		t.Fatalf("explicit windows retained %d completed snapshots, want <=64", got)
	}
}

type windowSource struct {
	calls atomic.Int32
	fn    func(context.Context, stats.Query) (Snapshot, error)
}

func (s *windowSource) Snapshot(ctx context.Context, q stats.Query) (Snapshot, error) {
	s.calls.Add(1)
	return s.fn(ctx, q)
}

func (*windowSource) Series(context.Context, stats.Query, bool, int) ([]stats.Series, error) {
	return nil, nil
}

func unixNanoCollides(a, b stats.Query) bool {
	return a.From.UnixNano() == b.From.UnixNano() && a.To.UnixNano() == b.To.UnixNano() &&
		a.PreviousFrom.UnixNano() == b.PreviousFrom.UnixNano() && a.PreviousTo.UnixNano() == b.PreviousTo.UnixNano()
}

func assertSnapshotCount(t *testing.T, c *Cached, q stats.Query, want int, label string) {
	t.Helper()
	got, err := c.Snapshot(t.Context(), q)
	if err != nil || got.OpenAlertCount != want {
		t.Fatalf("%s snapshot = %+v err=%v, want %d", label, got, err, want)
	}
}

func TestCacheKeysDistinguishUnixNanoOverflowWindows(t *testing.T) {
	earlyFrom := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	earlyTo := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	lateFrom := time.Date(2610, 7, 22, 23, 34, 33, 709551616, time.UTC)
	lateTo := time.Date(2610, 7, 23, 23, 34, 33, 709551616, time.UTC)
	early := stats.Query{From: earlyFrom, To: earlyTo, PreviousFrom: earlyFrom.Add(-24 * time.Hour), PreviousTo: earlyFrom}
	late := stats.Query{From: lateFrom, To: lateTo, PreviousFrom: lateFrom.Add(-24 * time.Hour), PreviousTo: lateFrom}

	if !unixNanoCollides(early, late) {
		t.Fatal("test fixture does not collide under UnixNano")
	}

	src := &windowSource{fn: func(_ context.Context, q stats.Query) (Snapshot, error) {
		if q.From.Equal(earlyFrom) {
			return Snapshot{OpenAlertCount: 1}, nil
		}
		return Snapshot{OpenAlertCount: 0}, nil
	}}
	c := &Cached{Source: src, TTL: time.Minute, Now: func() time.Time { return earlyTo }}
	if c.key(early) == c.key(late) {
		t.Fatal("windows differing by 2^64 ns share a cache key")
	}
	assertSnapshotCount(t, c, early, 1, "early")
	assertSnapshotCount(t, c, late, 0, "late")
	if got := src.calls.Load(); got != 2 {
		t.Fatalf("source calls = %d, want 2 independent computations", got)
	}

	// UTC-equivalent locations must still share one cache key.
	plus7 := time.FixedZone("UTC+7", 7*3600)
	equiv := stats.Query{
		From: earlyFrom.In(plus7), To: earlyTo.In(plus7),
		PreviousFrom: early.PreviousFrom.In(plus7), PreviousTo: early.PreviousTo.In(plus7),
	}
	if c.key(early) != c.key(equiv) {
		t.Fatal("UTC-equivalent explicit windows do not share a cache key")
	}
}

func mixedCompletionOrder(total int) []int {
	order := make([]int, 0, total)
	order = append(order, 0, 1)
	for i := total - 1; i >= 2; i-- {
		order = append(order, i)
	}
	return order
}

func assertDashboardDrainResults(t *testing.T, snaps []Snapshot, errs []error) {
	t.Helper()
	for i := range snaps {
		if errs[i] != nil || snaps[i].OpenAlertCount != i+1 {
			t.Fatalf("flight %d got snap=%+v err=%v, want count=%d", i, snaps[i], errs[i], i+1)
		}
	}
}

func TestCachedPrunesAfterConcurrentCompletions(t *testing.T) {
	const total = 65
	base := time.Date(2026, 11, 3, 12, 0, 1, 0, time.UTC)
	started := make(chan struct{}, total)
	release := make([]chan struct{}, total)
	queries := make([]stats.Query, total)
	for i := range total {
		release[i] = make(chan struct{})
		end := base.Add(time.Duration(i) * time.Millisecond)
		queries[i] = stats.Query{From: end.Add(-time.Hour), To: end}
	}

	src := &windowSource{fn: func(_ context.Context, q stats.Query) (Snapshot, error) {
		idx := int(q.To.Sub(base) / time.Millisecond)
		started <- struct{}{}
		<-release[idx]
		return Snapshot{OpenAlertCount: idx + 1}, nil
	}}
	c := &Cached{Source: src, TTL: time.Minute, Now: func() time.Time { return base }}

	var wg sync.WaitGroup
	errs := make([]error, total)
	snaps := make([]Snapshot, total)
	for i := range total {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			snaps[idx], errs[idx] = c.Snapshot(t.Context(), queries[idx])
		}(i)
	}
	for range total {
		<-started
	}
	assertDashboardEntryCount(t, c, total, "in-flight")

	order := mixedCompletionOrder(total)
	for _, idx := range order {
		close(release[idx])
		waitForPublished(t, c, c.key(queries[idx]))
	}
	wg.Wait()

	assertDashboardDrainResults(t, snaps, errs)
	c.mu.Lock()
	gotEntries := len(c.entries)
	_, hasLast := c.entries[c.key(queries[order[len(order)-1]])]
	c.mu.Unlock()
	const cacheCap = 64
	if gotEntries > cacheCap || !hasLast {
		t.Fatalf("completed entries = %d (want <= %d), hasLast=%v", gotEntries, cacheCap, hasLast)
	}
}

func assertDashboardEntryCount(t *testing.T, c *Cached, want int, label string) {
	t.Helper()
	c.mu.Lock()
	got := len(c.entries)
	c.mu.Unlock()
	if got != want {
		t.Fatalf("%s entries = %d, want %d", label, got, want)
	}
}

func waitForPublished(t *testing.T, c *Cached, key string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		e := c.entries[key]
		done := e != nil && !e.expires.IsZero()
		c.mu.Unlock()
		if done {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("entry %q never published", key)
}
