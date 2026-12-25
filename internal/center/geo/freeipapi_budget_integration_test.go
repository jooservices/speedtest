//go:build integration

package geo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/geo/budget"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/testenv"
)

func freeIPAPIBudgetPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	values, err := godotenv.Read("../../../.env")
	if err != nil {
		t.Fatal("a configured worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil || db.CheckDestructiveAllowed(cfg.AppEnv) != nil {
		t.Fatal("unsafe worktree test configuration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal("cannot connect to the isolated test database")
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}

func freeIPAPIRecorder(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US","cityName":"Fixture"}`)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func freeIPAPIBudgetTestInstance(t *testing.T, pool *pgxpool.Pool, now func() time.Time, endpoint string, rate, day int) (Fallback, *budget.Broker) {
	t.Helper()
	cfg := defaultProviderConfig()
	cfg.FreeIPAPIRequestsPerMinute, cfg.FreeIPAPIRequestsPerDay = rate, day
	broker, err := NewBudgetBroker(cfg, budget.NewPostgresStore(pool))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Budget = broker.WithClock(now)
	// Disable only the instance-local pacing in this test. The shared PostgreSQL pacing
	// and daily quotas remain active, so a simulated timestamp can straddle midnight.
	provider, err := newJSONProvider("freeipapi", endpoint, 0, "", cfg, parseFreeIPAPI, freeIPAPIEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	return provider, broker
}

func expectFreeIPAPILookup(t *testing.T, ctx context.Context, provider Fallback, accepted bool) {
	t.Helper()
	_, err := provider.Lookup(ctx, "198.51.100.7")
	if accepted && err != nil {
		t.Fatalf("expected an accepted lookup: %v", err)
	}
	if !accepted && !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("expected a refused quota reservation: %v", err)
	}
}

func expectOneConcurrentFreeIPAPILookup(t *testing.T, ctx context.Context, providers []Fallback) {
	t.Helper()
	outcomes := make(chan error, len(providers))
	for _, provider := range providers {
		go func() {
			_, err := provider.Lookup(ctx, "198.51.100.7")
			outcomes <- err
		}()
	}
	accepted := 0
	for range providers {
		err := <-outcomes
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrBudgetExhausted) {
			t.Fatalf("unexpected lookup error: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("admitted %d simultaneous lookups, want 1", accepted)
	}
}

func expectFreeIPAPICount(t *testing.T, ctx context.Context, broker *budget.Broker, requests *atomic.Int32, today int, total int32) {
	t.Helper()
	usage, err := broker.Usage(ctx, "freeipapi")
	if err != nil || usage.RequestsToday != today || requests.Load() != total {
		t.Fatalf("daily ledger=%d, loopback requests=%d, error=%v; want %d and %d",
			usage.RequestsToday, requests.Load(), err, today, total)
	}
}

func TestFreeIPAPIDurableShortWindowAcrossInstancesIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	server, requests := freeIPAPIRecorder(t)
	start := time.Date(2026, time.December, 24, 23, 59, 55, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	a, broker := freeIPAPIBudgetTestInstance(t, pool, clock, server.URL, 120, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, clock, server.URL, 120, 0)
	providers := []Fallback{a, b}

	expectOneConcurrentFreeIPAPILookup(t, ctx, providers)
	for i := 1; i < 10; i++ {
		now = start.Add(time.Duration(i) * 1010 * time.Millisecond)
		expectFreeIPAPILookup(t, ctx, providers[i%2], true)
		expectFreeIPAPILookup(t, ctx, providers[(i+1)%2], false)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 5, 10)

	restarted, b2 := freeIPAPIBudgetTestInstance(t, pool, clock, server.URL, 120, 0)
	now = start.Add(10*time.Second - time.Millisecond)
	expectFreeIPAPILookup(t, ctx, restarted, false)
	expectFreeIPAPICount(t, ctx, b2, requests, 5, 10)

	now = start.Add(10100 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, restarted, true)
	expectFreeIPAPICount(t, ctx, b2, requests, 6, 11)

	cooldown := now.Add(3 * time.Second)
	if err := b2.ObserveQuota(ctx, "freeipapi", -1, 3*time.Second, http.StatusTooManyRequests); err != nil {
		t.Fatal(err)
	}
	now = cooldown.Add(-time.Millisecond)
	expectFreeIPAPILookup(t, ctx, a, false)
	expectFreeIPAPICount(t, ctx, b2, requests, 6, 11)
	now = cooldown
	expectFreeIPAPILookup(t, ctx, a, true)
	expectFreeIPAPICount(t, ctx, b2, requests, 7, 12)
}

func TestFreeIPAPIBudgetKeepsLowerRateAndDailyLimitIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	server, requests := freeIPAPIRecorder(t)
	start := time.Date(2026, time.December, 24, 23, 59, 54, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	provider, broker := freeIPAPIBudgetTestInstance(t, pool, clock, server.URL, 30, 2)
	ctx = withProviderPurpose(ctx, budget.Interactive)
	expectFreeIPAPILookup(t, ctx, provider, true)
	now = start.Add(2 * time.Second)
	expectFreeIPAPILookup(t, ctx, provider, false)
	now = start.Add(2010 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, provider, true)
	now = start.Add(4020 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, provider, false)
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
	now = start.Add(6 * time.Second)
	expectFreeIPAPILookup(t, ctx, provider, true)
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 3)
}
