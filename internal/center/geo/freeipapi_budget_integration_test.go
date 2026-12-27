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

func freeIPAPIRecorder(t *testing.T) (*httptest.Server, *atomic.Int32, func() []time.Time) {
	t.Helper()
	var requests atomic.Int32
	var mu sync.Mutex
	var arrivals []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		arrivals = append(arrivals, time.Now())
		mu.Unlock()
		requests.Add(1)
		_, _ = fmt.Fprint(w, `{"ipAddress":"198.51.100.7","countryCode":"US","cityName":"Fixture"}`)
	}))
	t.Cleanup(server.Close)
	return server, &requests, func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), arrivals...)
	}
}

func freeIPAPIBudgetTestInstance(t *testing.T, pool *pgxpool.Pool, now func() time.Time, endpoint string, rate, day int, configure ...func(*ProviderConfig)) (Fallback, *budget.Broker) {
	t.Helper()
	cfg := defaultProviderConfig()
	cfg.FreeIPAPIRequestsPerMinute, cfg.FreeIPAPIRequestsPerDay = rate, day
	cfg.FreeIPAPIURL = endpoint
	cfg.IPWhoEnabled, cfg.RIPEStatEnabled = false, false
	for _, apply := range configure {
		apply(&cfg)
	}
	broker, err := NewBudgetBroker(cfg, budget.NewPostgresStore(pool))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Budget = broker.WithClock(now)
	// Exercise the production provider constructor, including its decision to
	// use the durable ledger as the sole pace source when a broker is present.
	// Keep the underlying provider so this fixture's explicit interactive purpose
	// is not overwritten by the background-only fallback wrapper.
	providers, err := extraProviders(cfg, nil)
	if err != nil || len(providers) != 1 || providers[0].Source() != "freeipapi" {
		t.Fatalf("FreeIPAPI fallback providers = %d, %v", len(providers), err)
	}
	return providers[0], broker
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

func TestAC2FreeIPAPISharedDatabaseClockIgnoresProcessSkewIntegration(t *testing.T) {
	pool, ctx := freeIPAPIBudgetPool(t)
	freeIPAPIAvoidDatabaseMidnight(t, ctx, pool)
	server, requests, arrivalTimes := freeIPAPIRecorder(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 60, 0)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 60, 0)
	const (
		spacing  = 1010 * time.Millisecond
		window   = 10 * time.Second
		attempts = 12
	)

	before := freeIPAPIDatabaseNow(t, ctx, pool)
	start := time.Now()
	burstCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	expectFreeIPAPILookup(t, burstCtx, a, true)
	deadline := nextFreeIPAPIAdmission(t, ctx, pool)
	firstAdmission := deadline.Add(-spacing)
	if firstAdmission.Before(before) || firstAdmission.After(freeIPAPIDatabaseNow(t, ctx, pool)) {
		t.Fatalf("first admission %s is outside its database-observed request interval", firstAdmission)
	}

	admitted, lastProvider := 1, 0
	for i := 1; i < attempts; i++ {
		// Reach the next real PostgreSQL admission time for requests 2–10.
		// Requests 11–12 arrive immediately after the tenth and must be refused
		// before HTTP, proving the provider path near the 10-in-10s boundary.
		if i < 10 {
			freeIPAPISleepUntil(t, burstCtx, pool, deadline.Add(10*time.Millisecond))
		}
		provider := a
		if i%2 == 1 {
			provider = b
		}
		_, err := provider.Lookup(burstCtx, "198.51.100.7")
		wantAccepted := i < 10
		if wantAccepted && err != nil {
			t.Fatalf("expected accepted burst attempt %d after %v: %v", i+1, time.Since(start), err)
		}
		if !wantAccepted && !errors.Is(err, ErrBudgetExhausted) {
			t.Fatalf("expected refused burst attempt %d after %v: %v", i+1, time.Since(start), err)
		}
		next := nextFreeIPAPIAdmission(t, ctx, pool)
		if err == nil {
			if got := next.Sub(deadline); got < spacing {
				t.Fatalf("admission spacing=%v, want at least %v", got, spacing)
			}
			deadline = next
			admitted++
			lastProvider = i % 2
		} else if !next.Equal(deadline) {
			t.Fatal("a refusal changed the durable pacing deadline")
		}
	}
	elapsed := time.Since(start)
	arrivals := arrivalTimes()
	if elapsed > window {
		t.Fatalf("burst took %v, want at most %v", elapsed, window)
	}
	if len(arrivals) != 10 || admitted != 10 {
		t.Fatalf("HTTP arrivals=%d, admissions=%d, want exactly 10 within the real 10-second window", len(arrivals), admitted)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, admitted, int32(admitted))
	first, last := arrivals[0], arrivals[len(arrivals)-1]
	if span := last.Sub(first); span >= window {
		t.Fatalf("10 provider arrivals span %v, want less than %v", span, window)
	}
	t.Logf("%d attempts, %d admissions in %v; first arrival=%s, last arrival=%s, span=%v",
		attempts, admitted, elapsed, first.Format(time.RFC3339Nano), last.Format(time.RFC3339Nano), last.Sub(first))

	peer := b
	if lastProvider == 1 {
		peer = a
	}
	freeIPAPISleepUntil(t, ctx, pool, deadline.Add(150*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, peer, true)
	nextDeadline := nextFreeIPAPIAdmission(t, ctx, pool)
	gap := nextDeadline.Sub(deadline)
	if gap < spacing {
		t.Fatalf("peer admission spacing=%v, want at least %v", gap, spacing)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, admitted+1, int32(admitted+1))
	t.Logf("peer admission separated by %v on the database clock", gap)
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
	server, requests, _ := freeIPAPIRecorder(t)
	a, broker := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(freeIPAPIClockSkew), server.URL, 30, 2)
	b, _ := freeIPAPIBudgetTestInstance(t, pool, freeIPAPISkewedClock(-freeIPAPIClockSkew), server.URL, 30, 2)
	ctx = withProviderPurpose(ctx, budget.Interactive)
	const spacing = 2010 * time.Millisecond

	before := freeIPAPIDatabaseNow(t, ctx, pool)
	expectFreeIPAPILookup(t, ctx, a, true)
	deadline := nextFreeIPAPIAdmission(t, ctx, pool)
	first := deadline.Add(-spacing)
	if first.Before(before) || first.After(freeIPAPIDatabaseNow(t, ctx, pool)) {
		t.Fatalf("first admission %s is outside its database-observed request interval", first)
	}

	freeIPAPISleepUntil(t, ctx, pool, first.Add(1110*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, b, false)
	if now := freeIPAPIDatabaseNow(t, ctx, pool); !now.Before(deadline) {
		t.Fatalf("early refusal observed too late: %s, deadline %s", now, deadline)
	}
	if got := nextFreeIPAPIAdmission(t, ctx, pool); !got.Equal(deadline) {
		t.Fatal("a pacing refusal changed the durable deadline")
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)

	freeIPAPISleepUntil(t, ctx, pool, deadline.Add(150*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, b, true)
	nextDeadline := nextFreeIPAPIAdmission(t, ctx, pool)
	if nextDeadline.Sub(deadline) < spacing {
		t.Fatalf("admission spacing=%v, want at least %v", nextDeadline.Sub(deadline), spacing)
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)

	freeIPAPISleepUntil(t, ctx, pool, nextDeadline.Add(150*time.Millisecond))
	expectFreeIPAPILookup(t, ctx, a, false) // pacing has elapsed, so the daily limit refuses
	if got := nextFreeIPAPIAdmission(t, ctx, pool); !got.Equal(nextDeadline) {
		t.Fatal("a daily-limit refusal changed the durable deadline")
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
}
