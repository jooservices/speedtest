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

func expectFreeIPAPICount(t *testing.T, ctx context.Context, broker *budget.Broker, requests *atomic.Int32, today int, total int32) {
	t.Helper()
	usage, err := broker.Usage(ctx, "freeipapi")
	if err != nil || usage.RequestsToday != today || requests.Load() != total {
		t.Fatalf("daily ledger=%d, loopback requests=%d, error=%v; want %d and %d",
			usage.RequestsToday, requests.Load(), err, today, total)
	}
}

// Time basis for the tests below: admission, pacing, cooldown deadlines and the UTC day are all
// taken from the real PostgreSQL clock_timestamp(). The two instances' process clocks are real
// time shifted by +26h and -26h, so trusting either process clock would split them across UTC days.
const freeIPAPIClockSkew = 26 * time.Hour

func freeIPAPISkewedClock(offset time.Duration) func() time.Time {
	return func() time.Time { return time.Now().Add(offset) }
}

func freeIPAPIDatabaseNow(t *testing.T, ctx context.Context, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var now time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatalf("read PostgreSQL clock: %v", err)
	}
	return now.UTC()
}

// freeIPAPIAvoidDatabaseMidnight waits (at most about 12s) so a real-time test never straddles a UTC day change.
func freeIPAPIAvoidDatabaseMidnight(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	now := freeIPAPIDatabaseNow(t, ctx, pool)
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	if wait := next.Sub(now); wait < 12*time.Second {
		time.Sleep(wait + 200*time.Millisecond)
	}
}

// freeIPAPISleepUntil sleeps until the PostgreSQL clock reaches target; it refuses waits above 6s.
func freeIPAPISleepUntil(t *testing.T, ctx context.Context, pool *pgxpool.Pool, target time.Time) {
	t.Helper()
	wait := target.Sub(freeIPAPIDatabaseNow(t, ctx, pool))
	if wait > 6*time.Second {
		t.Fatalf("refusing to sleep %v until database time %s", wait, target.Format(time.RFC3339Nano))
	}
	if wait > 0 {
		time.Sleep(wait)
	}
}

func freeIPAPIPersistedDeadline(t *testing.T, ctx context.Context, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var deadline *time.Time
	err := pool.QueryRow(ctx, `SELECT max(blocked_until) FROM geo_provider_usage WHERE provider = 'freeipapi'`).Scan(&deadline)
	if err != nil || deadline == nil {
		t.Fatalf("no persisted freeipapi cooldown deadline: value=%v error=%v", deadline, err)
	}
	return deadline.UTC()
}

// freeIPAPIQuotaServer is a loopback provider that answers 429 with X-Ttl=5 while limited is set.
func freeIPAPIQuotaServer(t *testing.T) (*httptest.Server, *atomic.Int32, *atomic.Bool) {
	t.Helper()
	var requests atomic.Int32
	var limited atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if limited.Load() {
			w.Header().Set("X-Ttl", "5")
			w.Header().Set("X-Rl", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US","cityName":"Fixture"}`)
	}))
	t.Cleanup(server.Close)
	return server, &requests, &limited
}

func nextFreeIPAPIAdmission(t *testing.T, ctx context.Context, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var next time.Time
	if err := pool.QueryRow(ctx, "SELECT next_request_at FROM geo_provider_usage WHERE provider=$1", freeIPAPIWindowKey).Scan(&next); err != nil {
		t.Fatalf("read the shared next-admission time: %v", err)
	}
	return next
}

func TestFreeIPAPISharedDatabaseClockIgnoresProcessSkewIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests := freeIPAPIRecorder(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 60, 0)
	const spacing = 1010 * time.Millisecond

	before := freeIPAPIDatabaseNow(t, ctx, pool)
	expectFreeIPAPILookup(t, ctx, a, true)
	firstDeadline := nextFreeIPAPIAdmission(t, ctx, pool)
	firstAdmission := firstDeadline.Add(-spacing)
	if firstAdmission.Before(before) || firstAdmission.After(freeIPAPIDatabaseNow(t, ctx, pool)) {
		t.Fatalf("first admission %s is outside its database-observed request interval", firstAdmission)
	}

	// An immediate application call can still reach PostgreSQL after the shared interval
	// under I/O pressure. Assert the spacing of admissions using the durable timestamps.
	_, err := b.Lookup(ctx, "198.51.100.7")
	if errors.Is(err, ErrBudgetExhausted) {
		expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
		if got := nextFreeIPAPIAdmission(t, ctx, pool); !got.Equal(firstDeadline) {
			t.Fatal("a refusal changed the durable pacing deadline")
		}
		freeIPAPISleepUntil(t, ctx, pool, firstDeadline.Add(150*time.Millisecond))
		expectFreeIPAPILookup(t, ctx, b, true)
	} else if err != nil {
		t.Fatalf("unexpected response from skewed instance: %v", err)
	}
	nextAdmission := nextFreeIPAPIAdmission(t, ctx, pool).Add(-spacing)
	if nextAdmission.Before(firstDeadline) {
		t.Fatalf("peer admitted at %s, want at or after %s", nextAdmission, firstDeadline)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
	t.Logf("two loopback admissions separated by %v on the database clock", nextAdmission.Sub(firstAdmission))
}

func TestFreeIPAPIRealTTL429RefusesAcrossInstancesThenResumesIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests, limited := freeIPAPIQuotaServer(t)
	limited.Store(true)
	a, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 60, 0)
	b, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 60, 0)

	// The real 429 with X-Ttl=5 reaches instance A over loopback; its error result is not the assertion.
	_, _ = a.Lookup(ctx, "198.51.100.7")
	if got := requests.Load(); got != 1 {
		t.Fatalf("loopback requests after the 429 = %d, want 1", got)
	}
	deadline := freeIPAPIPersistedDeadline(t, ctx, pool)
	if remaining := deadline.Sub(freeIPAPIDatabaseNow(t, ctx, pool)); remaining < 3*time.Second || remaining > 5*time.Second {
		t.Fatalf("persisted deadline %s is %v after the PostgreSQL clock, want within [3s, 5s]", deadline.Format(time.RFC3339Nano), remaining)
	}

	// Instance B never received the 429, so its local limiter cannot explain the refusal.
	limited.Store(false)
	expectFreeIPAPILookup(t, ctx, b, false)
	freeIPAPISleepUntil(t, ctx, pool, deadline.Add(-time.Second))
	early := freeIPAPIDatabaseNow(t, ctx, pool)
	if !early.Before(deadline) {
		t.Fatal("early cooldown control ran after the deadline")
	}
	expectFreeIPAPILookup(t, ctx, b, false)
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
	t.Logf("429 recorded one loopback request; skewed peer was refused %v before the persisted database deadline", deadline.Sub(early))

	// Resumption just after the persisted deadline, from the other instance.
	freeIPAPISleepUntil(t, ctx, pool, deadline.Add(150*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, b, true)
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
}

// The lower positive rate (30/min, 2010ms interval) and the daily limit of 2 are both still enforced
// on the PostgreSQL clock. The UTC day rollover itself is covered deterministically in the budget package.
func TestFreeIPAPIBudgetKeepsLowerRateAndDailyLimitIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests := freeIPAPIRecorder(t)
	provider, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 30, 2)
	ctx = withProviderPurpose(ctx, budget.Interactive)

	expectFreeIPAPILookup(t, ctx, provider, true)
	expectFreeIPAPILookup(t, ctx, provider, false) // paced by the 2010ms interval
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)

	time.Sleep(2100 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, provider, true)
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)

	time.Sleep(2100 * time.Millisecond)
	expectFreeIPAPILookup(t, ctx, provider, false) // pacing has elapsed, so the daily limit refuses
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
}
