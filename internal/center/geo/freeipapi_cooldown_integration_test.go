//go:build integration

package geo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestFreeIPAPIPersistsCooldownsLongerThanADayIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, header, value string
		atLeast             time.Duration
	}{
		{"retry-after two days", "Retry-After", "172800", 48*time.Hour - time.Minute},
		{"retry-after http date", "Retry-After", time.Now().Add(48 * time.Hour).UTC().Format(http.TimeFormat),
			48*time.Hour - time.Minute},
		{"x-ttl two days", "X-Ttl", "172800", 48*time.Hour - time.Minute},
		{"retry-after beyond a duration", "Retry-After", "9223372036854775807", 200 * 365 * 24 * time.Hour},
		{"x-ttl beyond an integer", "X-Ttl", "99999999999999999999", 200 * 365 * 24 * time.Hour},
		{"retry-after invalid", "Retry-After", "soon", 55 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, ctx := freeIPAPIBudgetPool(t)
			freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set(tc.header, tc.value)
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			t.Cleanup(server.Close)
			a, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
			b, broker := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
			_, _ = a.Lookup(ctx, "198.51.100.7")
			remaining := freeIPAPIPersistedDeadline(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool))
			if remaining < tc.atLeast {
				t.Fatalf("persisted cooldown is %v away, want at least %v", remaining, tc.atLeast)
			}
			if tc.value == "soon" && remaining > time.Minute {
				t.Fatalf("persisted cooldown is %v away, want the one minute fallback", remaining)
			}
			freeIPAPISleepUntil(t, ctx, pool, nextFreeIPAPIAdmission(t, ctx, pool).Add(10*time.Millisecond))
			expectFreeIPAPILookup(t, ctx, b, false)
			expectFreeIPAPICount(t, ctx, broker, &requests, 1, 1)
		})
	}
}

func TestFreeIPAPIUnrepresentableCooldownHoldsTheSlotWhenItCannotBeStoredIntegration(t *testing.T) {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "99999999999999999999")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	provider, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0)
	if _, err := provider.Lookup(ctx, "198.51.100.7"); !errors.Is(err, errCooldownNotPersisted) {
		t.Fatalf("lookup with an unstorable cooldown = %v", err)
	}
	remaining := nextFreeIPAPIAdmission(t, ctx, pool).Sub(freeIPAPIDatabaseNow(t, ctx, pool))
	if remaining < 200*365*24*time.Hour {
		t.Fatalf("slot is held for %v, want the unbounded cooldown", remaining)
	}
}
