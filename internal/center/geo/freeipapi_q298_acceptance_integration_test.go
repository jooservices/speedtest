//go:build integration

package geo

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// q298LoopbackGuard counts what the dispatch transport sends and never forwards a non-loopback request.
type q298LoopbackGuard struct {
	inner             http.RoundTripper
	loopback, outside atomic.Int32
}

func (g *q298LoopbackGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if !isLoopbackHost(req.URL.Hostname()) {
		g.outside.Add(1)
		return nil, errors.New("test refuses a non-loopback provider request")
	}
	g.loopback.Add(1)
	return g.inner.RoundTrip(req)
}

// q298CountedRequests sums every UTC day row, so a run that crosses midnight keeps its whole count.
func q298CountedRequests(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var total int
	if err := pool.QueryRow(ctx,
		`SELECT coalesce(sum(requests), 0) FROM geo_provider_usage WHERE provider = 'freeipapi'`).Scan(&total); err != nil {
		t.Fatalf("read the persisted freeipapi request count: %v", err)
	}
	return total
}

// q298PacedLookup reads the durable deadline, whether a lease is held (never the token) and the database clock in
// one statement, then waits on the test context until the deadline and the wake margin have passed.
//
// Without a lease the wait keeps the shared 6s ceiling. While a row holds a lease, its admission can follow the
// lease expiry, which a release that fails at its settlement limit leaves in place (the product fails closed).
// Both instances use the default timeout at 60/min over serial loopback traffic, so that wait is bounded by the
// production lease hold, one 1.010s pacing interval and the wake margin.
func q298PacedLookup(t *testing.T, ctx context.Context, pool *pgxpool.Pool, provider Fallback) {
	t.Helper()
	const (
		ceiling    = 6 * time.Second
		spacing    = 1010 * time.Millisecond
		wakeMargin = 10 * time.Millisecond
	)
	var next, now time.Time
	var leased bool
	if err := pool.QueryRow(ctx, `SELECT next_request_at, lease_token IS NOT NULL, clock_timestamp()
FROM geo_provider_usage WHERE provider=$1`, freeIPAPIWindowKey).Scan(&next, &leased, &now); err != nil {
		t.Fatalf("read the shared next-admission time, lease state and database clock: %v", err)
	}
	target := next.Add(wakeMargin)
	wait := target.Sub(now)
	limit := ceiling
	if leased {
		limit = freeIPAPILeaseHold(defaultProviderConfig().Timeout) + spacing + wakeMargin
	}
	if wait > limit {
		t.Fatalf("refusing to sleep %v until database time %s (lease held=%t, limit %v)",
			wait, target.UTC().Format(time.RFC3339Nano), leased, limit)
	}
	if wait > 0 {
		if err := sleepContext(ctx, wait); err != nil {
			t.Fatalf("wait for the next admission: %v", err)
		}
	}
	expectFreeIPAPILookup(t, ctx, provider, true)
}

// q298EarlyAttempt makes the lookup that should land before the persisted deadline and reports whether it was
// admitted. A scheduler pause can start it after the deadline; that attempt is the valid next request and must
// reach the provider once. An attempt that did start before the deadline must be refused without sending
// anything, without moving the deadline and without changing either count.
func q298EarlyAttempt(t *testing.T, ctx context.Context, pool *pgxpool.Pool, provider Fallback, requests *atomic.Int32) bool {
	t.Helper()
	deadline := nextFreeIPAPIAdmission(t, ctx, pool)
	counted, sent := q298CountedRequests(t, ctx, pool), requests.Load()
	if freeIPAPIAttemptBefore(t, ctx, pool, provider, deadline) {
		if got := requests.Load(); got != sent+1 {
			t.Fatalf("loopback requests after an attempt admitted past the deadline = %d, want %d", got, sent+1)
		}
		if got := q298CountedRequests(t, ctx, pool); got != counted+1 {
			t.Fatalf("persisted count after an admission = %d, want %d", got, counted+1)
		}
		return true
	}
	if got := nextFreeIPAPIAdmission(t, ctx, pool); !got.Equal(deadline) {
		t.Fatal("a pacing refusal changed the durable deadline")
	}
	if got := requests.Load(); got != sent {
		t.Fatalf("loopback requests after a refusal = %d, want %d", got, sent)
	}
	if got := q298CountedRequests(t, ctx, pool); got != counted {
		t.Fatalf("persisted count after a refusal = %d, want %d", got, counted)
	}
	return false
}

// q298AssertRollingWindow checks the closed window starting at every arrival; any busiest window starts at one.
func q298AssertRollingWindow(t *testing.T, arrivals []time.Time, window time.Duration, limit int) {
	t.Helper()
	fewest, most := len(arrivals), 0
	for i, start := range arrivals {
		count := 0
		for _, arrival := range arrivals[i:] {
			if arrival.Sub(start) <= window {
				count++
			}
		}
		fewest, most = min(fewest, count), max(most, count)
	}
	shortest, longest := time.Duration(1<<63-1), time.Duration(0)
	for i := limit; i < len(arrivals); i++ {
		span := arrivals[i].Sub(arrivals[i-limit])
		shortest, longest = min(shortest, span), max(longest, span)
	}
	t.Logf("rolling %v windows: min count=%d, max count=%d (limit %d); spans of %d consecutive arrivals: min=%v, max=%v",
		window, fewest, most, limit, limit+1, shortest, longest)
	if most > limit {
		t.Errorf("a rolling %v window holds %d arrivals, want at most %d", window, most, limit)
	}
}

// JOOST-298 AC1: two instances sharing the PostgreSQL ledger never exceed 10 arrivals in 10s or 60 in 60s.
// Runs in real time for about a minute.
func TestAC1FreeIPAPISharedLedgerHoldsBothRollingWindowsIntegration(t *testing.T) {
	pool, _ := freeIPAPIBudgetPool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	server, requests, arrivalTimes := freeIPAPIRecorder(t)
	a, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	providers := []Fallback{a, b}
	guards := make([]*q298LoopbackGuard, len(providers))
	for i, provider := range providers {
		dispatch, ok := provider.(*jsonProvider).core.client.Transport.(*freeIPAPIDispatchTransport)
		if !ok {
			t.Fatal("the standard constructor did not install the FreeIPAPI dispatch transport")
		}
		guards[i] = &q298LoopbackGuard{inner: dispatch.base}
		dispatch.base = guards[i]
	}

	expectFreeIPAPILookup(t, ctx, a, true)
	for i := 1; i < 60; i++ {
		q298PacedLookup(t, ctx, pool, providers[i%2])
	}
	// Request 61 is the early attempt when the scheduler delayed it past the deadline, else the paced lookup.
	if q298EarlyAttempt(t, ctx, pool, a, requests) {
		t.Log("the early attempt started after the persisted deadline and was admitted as request 61")
	} else {
		q298PacedLookup(t, ctx, pool, a)
	}

	arrivals := arrivalTimes()
	counted := q298CountedRequests(t, ctx, pool)
	t.Logf("loopback arrivals=%d, persisted freeipapi request count=%d", len(arrivals), counted)
	if len(arrivals) != 61 || counted != 61 {
		t.Fatalf("loopback arrivals=%d, persisted count=%d, want 61 and 61", len(arrivals), counted)
	}
	for i, guard := range guards {
		if guard.outside.Load() != 0 {
			t.Fatalf("instance %d attempted %d non-loopback requests", i, guard.outside.Load())
		}
	}
	if sent := guards[0].loopback.Load() + guards[1].loopback.Load(); sent != 61 {
		t.Fatalf("outbound loopback requests = %d, want 61", sent)
	}
	for i, arrival := range arrivals {
		t.Logf("arrival %02d at %s (+%v)", i+1, arrival.Format(time.RFC3339Nano), arrival.Sub(arrivals[0]))
	}
	q298AssertRollingWindow(t, arrivals, 10*time.Second, 10)
	q298AssertRollingWindow(t, arrivals, time.Minute, 60)
}
