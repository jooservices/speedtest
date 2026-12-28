//go:build integration

package geo

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/geo/budget"
)

// JOOST-298: the nightly backfill waits for the shared pacing slot, and still stops on a real quota refusal.
func TestFreeIPAPIBackfillWaitsForPacingButNotForQuotaIntegration(t *testing.T) {
	for name, tc := range map[string]struct {
		rate, day, status   int
		processed, arrivals int
		spacing             time.Duration
	}{
		"60 per minute": {rate: 60, status: http.StatusOK, processed: 2, arrivals: 2, spacing: 1010 * time.Millisecond},
		"30 per minute": {rate: 30, status: http.StatusOK, processed: 2, arrivals: 2, spacing: 2010 * time.Millisecond},
		// Background work may use 80% of the daily cap, so a cap of two allows one request.
		"daily cap": {rate: 60, day: 2, status: http.StatusOK, processed: 1, arrivals: 1},
		"429":       {rate: 60, status: http.StatusTooManyRequests, processed: 1, arrivals: 1},
	} {
		t.Run(name, func(t *testing.T) {
			pool, ctx := freeIPAPIBudgetPool(t)
			freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
			var mu sync.Mutex
			var arrivals []time.Time
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				arrivals = append(arrivals, time.Now())
				mu.Unlock()
				if tc.status != http.StatusOK {
					w.Header().Set("X-Ttl", "60")
					w.WriteHeader(tc.status)
					return
				}
				_, _ = fmt.Fprintf(w, `{"ipAddress":%q,"countryCode":"US","cityName":"Fixture"}`, path.Base(r.URL.Path))
			}))
			t.Cleanup(server.Close)
			provider, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, tc.rate, tc.day)
			if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES('198.51.100.7'),('198.51.100.8')`); err != nil {
				t.Fatal(err)
			}
			cache := NewPostgresCache(pool)
			job := &Backfill{DB: pool, Cache: cache, MaxPerRun: 2,
				Resolver: NewResolver(cache, nil, budgetProviders([]Fallback{provider}, broker)...).WithPurpose(budget.Background)}
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			processed, err := job.RunOnce(runCtx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || processed != tc.processed || len(arrivals) != tc.arrivals {
				t.Fatalf("processed=%d arrivals=%d error=%v; want %d and %d", processed, len(arrivals), err, tc.processed, tc.arrivals)
			}
			if tc.spacing > 0 && arrivals[1].Sub(arrivals[0]) < tc.spacing {
				t.Fatalf("arrivals %v apart, want at least %v", arrivals[1].Sub(arrivals[0]), tc.spacing)
			}
		})
	}
}
