//go:build integration

package geo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// freeIPAPIHeldServer answers its first request only after release is called.
func freeIPAPIHeldServer(t *testing.T) (*httptest.Server, *atomic.Int32, <-chan struct{}, func()) {
	t.Helper()
	var requests atomic.Int32
	arrived, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(arrived)
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US"}`)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release)
	return server, &requests, arrived, release
}

func TestFreeIPAPIAllowsOneRequestInFlightAcrossInstancesIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests, arrived, release := freeIPAPIHeldServer(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	first := make(chan error, 1)
	go func() {
		_, err := a.Lookup(ctx, "198.51.100.7")
		first <- err
	}()
	<-arrived
	// Past the spacing interval, only the lease can refuse a peer.
	time.Sleep(1200 * time.Millisecond)
	var wg sync.WaitGroup
	for i := range 20 {
		provider := []Fallback{a, b}[i%2]
		wg.Go(func() {
			if _, err := provider.Lookup(ctx, "198.51.100.7"); !errors.Is(err, ErrBudgetExhausted) {
				t.Errorf("peer lookup during an in-flight request = %v", err)
			}
		})
	}
	wg.Wait()
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
	released := freeIPAPIDatabaseNow(t, ctx, pool)
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	next := nextFreeIPAPIAdmission(t, ctx, pool)
	if gap := next.Sub(released); gap < 1010*time.Millisecond || gap > 2*time.Second {
		t.Fatalf("next admission is %v after completion, want 1.010s from completion", gap)
	}
	expectFreeIPAPILookup(t, ctx, b, false)
	freeIPAPISleepUntil(t, ctx, pool, next.Add(10*time.Millisecond))
	started := time.Now()
	expectFreeIPAPILookup(t, ctx, b, true)
	t.Logf("one admitted lookup (reserve, fresh dial, response, release) took %v", time.Since(started))
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
}

func TestFreeIPAPICancellationAndTimeoutReleaseTheLeaseIntegration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		failures int
	}{{"caller cancellation", true, 0}, {"provider timeout", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			pool, ctx := freeIPAPIBudgetPool(t)
			freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
			server, requests, arrived, _ := freeIPAPIHeldServer(t)
			provider, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
			core := provider.(*jsonProvider).core
			lookupCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			want := context.Canceled
			if tc.cancel {
				go func() {
					<-arrived
					cancel()
				}()
			} else {
				core.timeout, want = 2*time.Second, nil
			}
			_, err := provider.Lookup(lookupCtx, "198.51.100.7")
			if err == nil || (want != nil && !errors.Is(err, want)) {
				t.Fatalf("lookup = %v", err)
			}
			var held bool
			if err := pool.QueryRow(ctx, `SELECT lease_token IS NOT NULL FROM geo_provider_usage WHERE provider=$1`, freeIPAPIWindowKey).Scan(&held); err != nil || held {
				t.Fatalf("lease held=%v error=%v", held, err)
			}
			if gap := nextFreeIPAPIAdmission(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool)); gap > 1010*time.Millisecond {
				t.Fatalf("next admission is %v away, want at most the spacing interval", gap)
			}
			expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
			if core.breaker.failures != tc.failures {
				t.Fatalf("breaker failures=%d, want %d", core.breaker.failures, tc.failures)
			}
		})
	}
}

func TestFreeIPAPIKeepsTheLeaseWhenTheCooldownCannotBeStoredIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	if _, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION joost298_refuse_cooldown() RETURNS trigger LANGUAGE plpgsql
AS $$ BEGIN IF NEW.blocked_until IS NOT NULL THEN RAISE EXCEPTION 'cooldown refused'; END IF; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS joost298_refuse_cooldown() CASCADE`)
	})
	if _, err := pool.Exec(ctx, `CREATE TRIGGER joost298_refuse_cooldown BEFORE INSERT OR UPDATE ON geo_provider_usage
FOR EACH ROW EXECUTE FUNCTION joost298_refuse_cooldown()`); err != nil {
		t.Fatal(err)
	}
	server, requests := freeIPAPIRetryAfterServer(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	if _, err := a.Lookup(ctx, "198.51.100.7"); !errors.Is(err, errCooldownNotPersisted) {
		t.Fatalf("lookup with an unstorable cooldown = %v", err)
	}
	if failures := a.(*jsonProvider).core.breaker.failures; failures != 0 {
		t.Fatalf("a local cooldown write failure counted against the provider: failures=%d", failures)
	}
	remaining := nextFreeIPAPIAdmission(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool))
	if remaining < 63*time.Second || remaining > 65*time.Second {
		t.Fatalf("lease holds for %v, want the advertised 65s", remaining)
	}
	// Beyond the spacing interval the unreleased lease still refuses the peer.
	time.Sleep(1200 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, b, false)
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
}

// freeIPAPIRetryAfterServer answers every request with 429 and only the documented Retry-After.
func freeIPAPIRetryAfterServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "65")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	return server, &requests
}

func TestFreeIPAPIRetryAfterIsDurableAcrossInstancesIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests := freeIPAPIRetryAfterServer(t)
	a, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	b, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	_, _ = a.Lookup(ctx, "198.51.100.7")
	remaining := freeIPAPIPersistedDeadline(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool))
	if remaining < 63*time.Second || remaining > 65*time.Second {
		t.Fatalf("persisted cooldown is %v away, want the advertised 65s", remaining)
	}
	// Pacing has elapsed here, so only the cooldown can refuse the peer.
	freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(150*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, b, false)
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
}
