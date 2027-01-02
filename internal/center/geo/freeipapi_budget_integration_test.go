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
	return freeIPAPIBudgetPoolWithTiming(t, 30*time.Second, nil)
}

func freeIPAPIBudgetPoolWithTiming(t *testing.T, operationTimeout time.Duration, afterSetup func()) (*pgxpool.Pool, context.Context) {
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
	setupCtx, setupCancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer setupCancel()
	pool, err := db.Open(setupCtx, cfg.Database)
	if err != nil {
		t.Fatal("cannot connect to the isolated test database")
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	if afterSetup != nil {
		afterSetup()
	}
	ctx, cancel := context.WithTimeout(t.Context(), operationTimeout)
	t.Cleanup(cancel)
	return pool, ctx
}

func TestFreeIPAPIBudgetOperationContextStartsAfterSetupIntegration(t *testing.T) {
	delayed := false
	_, ctx := freeIPAPIBudgetPoolWithTiming(t, 500*time.Millisecond, func() {
		delayed = true
		time.Sleep(700 * time.Millisecond)
	})
	if !delayed {
		t.Fatal("the injected setup delay did not run")
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("operation context expired before setup completed: %v", err)
	}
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

// freeIPAPIAttemptBefore makes one lookup meant to start shortly before deadline (a durable pacing or
// cooldown time) and judges it against the PostgreSQL clock, so a scheduler pause that carries the call past
// the deadline is accepted as the valid admission it is. It reports whether the lookup was admitted. A refusal
// must have started before the deadline; an admission must not have finished before it.
func freeIPAPIAttemptBefore(t *testing.T, ctx context.Context, pool *pgxpool.Pool, provider Fallback, deadline time.Time) bool {
	t.Helper()
	pre := freeIPAPIDatabaseNow(t, ctx, pool)
	_, err := provider.Lookup(ctx, "198.51.100.7")
	post := freeIPAPIDatabaseNow(t, ctx, pool)
	switch {
	case err == nil:
		if post.Before(deadline) {
			t.Fatalf("lookup was admitted at database time %s, before the durable deadline %s", post.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano))
		}
		return true
	case errors.Is(err, ErrBudgetExhausted):
		if !pre.Before(deadline) {
			t.Fatalf("lookup was refused at database time %s although the durable deadline %s had already passed", pre.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano))
		}
		return false
	default:
		t.Fatalf("lookup before the durable deadline failed with an unexpected error: %v", err)
		return false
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
		spacing = 1010 * time.Millisecond
		rounds  = 3
		// delayedRounds simulate a stalled scheduler: the early cross-instance attempt of
		// each of the first rounds starts after the durable deadline (spacing is 1.010s),
		// so it is validly admitted rather than refused.
		delayedRounds  = 2
		schedulerDelay = 1250 * time.Millisecond
	)

	// attempt performs one lookup and checks it against the PostgreSQL clock sampled
	// before and after the call: a call that began at or after the durable deadline
	// must be admitted, a call that ended before it must be refused without HTTP and
	// without moving the deadline, and an admission must keep the minimum spacing.
	admitted, refused := 0, 0
	var deadline time.Time
	attempt := func(label string, provider Fallback) bool {
		t.Helper()
		pre := freeIPAPIDatabaseNow(t, ctx, pool)
		_, err := provider.Lookup(ctx, "198.51.100.7")
		post := freeIPAPIDatabaseNow(t, ctx, pool)
		next := nextFreeIPAPIAdmission(t, ctx, pool)
		switch {
		case err == nil:
			if !deadline.IsZero() {
				if post.Before(deadline) {
					t.Fatalf("%s was admitted at database time %s, before the durable deadline %s", label, post.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano))
				}
				if got := next.Sub(deadline); got < spacing {
					t.Fatalf("%s admission spacing=%v, want at least %v", label, got, spacing)
				}
			}
			deadline = next
			admitted++
		case !errors.Is(err, ErrBudgetExhausted):
			t.Fatalf("%s failed with an unexpected error: %v", label, err)
		default:
			if !pre.Before(deadline) {
				t.Fatalf("%s was refused at database time %s although the durable deadline %s had already passed", label, pre.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano))
			}
			if !next.Equal(deadline) {
				t.Fatalf("%s refusal changed the durable deadline from %s to %s", label, deadline.Format(time.RFC3339Nano), next.Format(time.RFC3339Nano))
			}
			refused++
		}
		if got := requests.Load(); got != int32(admitted) {
			t.Fatalf("%s: HTTP arrivals=%d, admissions=%d; a refusal must not reach the provider", label, got, admitted)
		}
		return err == nil
	}

	before := freeIPAPIDatabaseNow(t, ctx, pool)
	if !attempt("first lookup", a) {
		t.Fatal("the first lookup on an empty ledger must be admitted")
	}
	after := freeIPAPIDatabaseNow(t, ctx, pool)
	if first := deadline.Add(-spacing); first.Before(before) || first.After(after) {
		t.Fatalf("first admission %s is outside its database-observed request interval [%s, %s]", first.Format(time.RFC3339Nano), before.Format(time.RFC3339Nano), after.Format(time.RFC3339Nano))
	}

	providers := [2]Fallback{a, b}
	for round := 0; round < rounds; round++ {
		// Always try the other instance first: its process clock is skewed the opposite
		// way. If the attempt starts before the durable deadline it must be refused
		// before any HTTP send; if it starts after (always so in the delayed rounds) it
		// must be admitted. attempt checks either outcome against the PostgreSQL clock.
		peer := providers[(round+1)%2]
		if round < delayedRounds {
			time.Sleep(schedulerDelay)
		}
		attempt(fmt.Sprintf("early cross-instance lookup, round %d", round+1), peer)
		freeIPAPISleepUntil(t, ctx, pool, deadline.Add(10*time.Millisecond))
		if !attempt(fmt.Sprintf("post-deadline lookup, round %d", round+1), providers[round%2]) {
			t.Fatalf("lookup after the database deadline in round %d was refused", round+1)
		}
	}

	arrivals := arrivalTimes()
	// No minimum refusal count: a refusal needs the early attempt to land before the
	// durable deadline, which a loaded host may not allow. Each outcome was already
	// checked against the PostgreSQL clock, so only the totals are asserted.
	if attempts := 1 + 2*rounds; len(arrivals) != admitted || admitted+refused != attempts || admitted < rounds+1 {
		t.Fatalf("HTTP arrivals=%d, admissions=%d, refusals=%d; want arrivals equal to admissions, admissions plus refusals equal to %d attempts and at least %d admissions", len(arrivals), admitted, refused, attempts, rounds+1)
	}
	for i := 1; i < len(arrivals); i++ {
		if arrivals[i].Before(arrivals[i-1]) {
			t.Fatalf("provider arrival %d precedes arrival %d", i+1, i)
		}
	}
	expectFreeIPAPICount(t, ctx, broker, requests, admitted, int32(admitted))
	t.Logf("%d admissions, %d early refusals, %d arrivals, final database deadline %s",
		admitted, refused, len(arrivals), deadline.Format(time.RFC3339Nano))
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
	if freeIPAPIAttemptBefore(t, ctx, pool, b, deadline) {
		// The scheduler held the control past the persisted deadline, so this is the valid resumption.
		expectFreeIPAPICount(t, ctx, broker, requests, 2, 2)
		return
	}
	expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
	t.Logf("429 recorded one loopback request; skewed peer was refused before the persisted database deadline")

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
	// A scheduler pause past the deadline turns this attempt into the valid second admission.
	if !freeIPAPIAttemptBefore(t, ctx, pool, b, deadline) {
		if got := nextFreeIPAPIAdmission(t, ctx, pool); !got.Equal(deadline) {
			t.Fatal("a pacing refusal changed the durable deadline")
		}
		expectFreeIPAPICount(t, ctx, broker, requests, 1, 1)
		freeIPAPISleepUntil(t, ctx, pool, deadline.Add(150*time.Millisecond))
		expectFreeIPAPILookup(t, ctx, b, true)
	}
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
