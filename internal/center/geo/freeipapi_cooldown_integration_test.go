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

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestFreeIPAPIPersistsCooldownsLongerThanADayIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, header, value string
		atLeast             time.Duration
	}{
		{"retry-after two days", "Retry-After", "172800", 48*time.Hour - time.Minute},
		// An empty value makes the mock generate the absolute date when it responds, after the prior cases
		// and this case's database setup, so neither can age the fixture.
		{"retry-after http date", "Retry-After", "", 48*time.Hour - time.Minute},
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
				value := tc.value
				if value == "" {
					value = time.Now().Add(48 * time.Hour).UTC().Format(http.TimeFormat)
				}
				w.Header().Set(tc.header, value)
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
	freeIPAPIUsageTrigger(t, ctx, pool,
		`IF NEW.blocked_until IS NOT NULL THEN RAISE EXCEPTION 'cooldown refused'; END IF;`)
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

// freeIPAPIUsageTrigger injects a database fault into every ledger write until the returned function runs.
func freeIPAPIUsageTrigger(t *testing.T, ctx context.Context, pool *pgxpool.Pool, body string) func() {
	t.Helper()
	drop := func() {
		if _, err := pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS joost298_usage_fault() CASCADE`); err != nil {
			t.Errorf("drop the fault trigger: %v", err)
		}
	}
	t.Cleanup(drop)
	if _, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION joost298_usage_fault() RETURNS trigger LANGUAGE plpgsql
AS $$ BEGIN `+body+` RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TRIGGER joost298_usage_fault BEFORE INSERT OR UPDATE ON geo_provider_usage
FOR EACH ROW EXECUTE FUNCTION joost298_usage_fault()`); err != nil {
		t.Fatal(err)
	}
	return drop
}

// Each fault outlasts the provider timeout, so it surfaces only after the request deadline has passed.
func TestFreeIPAPIDelayedLedgerFaultLeavesTheBreakerClosedIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, fault string
		want        error
		accepted    bool
	}{
		{"cooldown write", `IF NEW.blocked_until IS NOT NULL THEN PERFORM pg_sleep(1); RAISE EXCEPTION 'cooldown refused'; END IF;`,
			errCooldownNotPersisted, false},
		{"reservation", `PERFORM pg_sleep(1);`, errQuotaStoreUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, ctx := freeIPAPIBudgetPool(t)
			freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
			var limited atomic.Bool
			limited.Store(tc.want == errCooldownNotPersisted)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if limited.Load() {
					w.Header().Set("Retry-After", "30")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = w.Write([]byte(`{"ipAddress":"198.51.100.7","countryCode":"US","cityName":"Fixture"}`))
			}))
			t.Cleanup(server.Close)
			provider, _ := freeIPAPIBudgetTestInstance(t, pool, time.Now, server.URL, 60, 0, func(cfg *ProviderConfig) {
				cfg.Timeout, cfg.FailureThreshold = 500*time.Millisecond, 1
			})
			drop := freeIPAPIUsageTrigger(t, ctx, pool, tc.fault)
			if _, err := provider.Lookup(ctx, "198.51.100.7"); !errors.Is(err, tc.want) {
				t.Fatalf("lookup with a delayed ledger fault = %v, want %v", err, tc.want)
			}
			drop()
			// An open breaker would answer neither with success nor with a quota refusal.
			expectFreeIPAPILookup(t, ctx, provider, tc.accepted)
		})
	}
}
