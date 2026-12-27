//go:build integration

package budget

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Time basis: every instant below is injected through the unexported PostgresStore.databaseNow seam,
// so each reservation is counted at an exactly scripted PostgreSQL instant. The persistence and
// the atomic counters are the real PostgreSQL ones; no fake store is involved.
type scriptedDatabaseClock struct{ nanos atomic.Int64 }

func (c *scriptedDatabaseClock) set(at time.Time) { c.nanos.Store(at.UnixNano()) }

func (c *scriptedDatabaseClock) read(context.Context, DB) (time.Time, error) {
	return time.Unix(0, c.nanos.Load()).UTC(), nil
}

func scriptedPostgresStore(pool *pgxpool.Pool, clock *scriptedDatabaseClock) *PostgresStore {
	store := NewPostgresStore(pool)
	store.databaseNow = clock.read
	return store
}

func reserveScriptedDaily(ctx context.Context, store *PostgresStore, provider string, dailyLimit int) (bool, error) {
	return store.reserveAtDatabaseTime(ctx, []string{provider}, func(now time.Time, _ map[string]int) []Reservation {
		return []Reservation{{Provider: provider, Day: utcDay(now), Minute: now.Truncate(time.Minute), Now: now, DailyLimit: dailyLimit}}
	})
}

func TestDatabaseClockWindowRejectsElevenInNinePointOneSecondsIntegration(t *testing.T) {
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	const provider, window = "freeipapi", "freeipapi-window"
	limits := map[string]Limit{
		provider: {PerMinute: 60, DatabaseClock: true},
		window:   {PerMinute: 60, MinuteWindow: true, DatabaseClock: true},
	}
	var brokers []*Broker
	for range 2 {
		broker, err := New(limits, scriptedPostgresStore(pool, clock), 0)
		if err != nil {
			t.Fatal(err)
		}
		brokers = append(brokers, broker.WithClock(func() time.Time {
			t.Fatal("database-clock provider consulted the process clock")
			return time.Time{}
		}))
	}
	admit := func(broker *Broker, at time.Time, want bool) {
		t.Helper()
		clock.set(at)
		ok, err := broker.AllowTogether(ctx, Interactive, provider, window)
		if err != nil || ok != want {
			t.Fatalf("database time %s admitted=(%v,%v), want (%v,nil)", at.Format(time.RFC3339Nano), ok, err, want)
		}
	}
	start := time.Date(2026, time.December, 24, 23, 59, 55, 0, time.UTC)
	for i := range 10 {
		if i == 5 {
			// The previous accepted request was at 23:59:59.040 UTC.
			admit(brokers[1], start.Add(5*time.Second), false)
		}
		admit(brokers[i%2], start.Add(time.Duration(i)*1010*time.Millisecond), true)
	}
	admit(brokers[1], start.Add(9100*time.Millisecond), false)
	store := scriptedPostgresStore(pool, clock)
	expectCounts := func(firstDay, secondDay int) {
		t.Helper()
		for _, check := range []struct {
			at   time.Time
			want int
		}{{start, firstDay}, {start.Add(5 * time.Second), secondDay}} {
			if used, err := store.Used(ctx, provider, utcDay(check.at)); err != nil || used != check.want {
				t.Fatalf("day %s count=(%d,%v), want (%d,nil)", check.at.Format("2006-01-02"), used, err, check.want)
			}
		}
	}
	expectCounts(5, 5)
	var rows int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM geo_provider_usage WHERE provider = $1", window).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("durable window across midnight: rows=%d, error=%v", rows, err)
	}
	admit(brokers[0], start.Add(10100*time.Millisecond), true)
	for i := 1; i < 50; i++ {
		admit(brokers[i%2], start.Add(10100*time.Millisecond+time.Duration(i)*1010*time.Millisecond), true)
	}
	expectCounts(5, 55)
	admit(brokers[0], start.Add(59999*time.Millisecond), false)
	expectCounts(5, 55)
	admit(brokers[0], start.Add(60600*time.Millisecond), true)
	expectCounts(5, 56)
	t.Log("60 admissions through t=59.59s; t=59.999s refused with 60 persisted; next admitted at t=60.6s")
}

func TestDatabaseClockCooldownRejectsEarlyAcrossMidnightIntegration(t *testing.T) {
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	store := scriptedPostgresStore(pool, clock)
	const provider = "cooldown-midnight"
	blockedAt := time.Date(2026, time.December, 24, 23, 59, 58, 0, time.UTC)
	wantDeadline := blockedAt.Add(5 * time.Second) // 2026-12-25 00:00:03 UTC
	clock.set(blockedAt)
	if err := store.blockAtDatabaseTime(ctx, provider, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	var persisted time.Time
	if err := pool.QueryRow(ctx, `SELECT max(blocked_until) FROM geo_provider_usage WHERE provider = $1`, provider).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if !persisted.Equal(wantDeadline) {
		t.Fatalf("persisted deadline %s, want %s", persisted.UTC().Format(time.RFC3339Nano), wantDeadline.Format(time.RFC3339Nano))
	}
	for _, step := range []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, time.December, 24, 23, 59, 59, 0, time.UTC), false},
		{time.Date(2026, time.December, 25, 0, 0, 0, 500*int(time.Millisecond), time.UTC), false},
		{wantDeadline.Add(-time.Millisecond), false},
		{wantDeadline, true},
	} {
		clock.set(step.at)
		ok, err := reserveScriptedDaily(ctx, store, provider, 0)
		if err != nil || ok != step.want {
			t.Fatalf("database time %s admitted=(%v,%v), want (%v,nil); deadline %s",
				step.at.Format("2006-01-02 15:04:05.000"), ok, err, step.want, wantDeadline.Format("2006-01-02 15:04:05.000"))
		}
	}
}

func TestDatabaseClockAtomicCounterSurvivesRestartAndDayChangeIntegration(t *testing.T) {
	pool, ctx := budgetIntegrationPool(t)
	clock := &scriptedDatabaseClock{}
	const provider, dailyLimit = "daily-database-clock", 3
	day1 := time.Date(2026, time.December, 24, 23, 59, 59, 0, time.UTC)
	day2 := time.Date(2026, time.December, 25, 0, 0, 1, 0, time.UTC)
	clock.set(day1)
	stores := []*PostgresStore{scriptedPostgresStore(pool, clock), scriptedPostgresStore(pool, clock)}

	var wg sync.WaitGroup
	var accepted atomic.Int32
	for i := range 40 {
		wg.Go(func() {
			ok, err := reserveScriptedDaily(ctx, stores[i%2], provider, dailyLimit)
			if err != nil {
				t.Error(err)
			} else if ok {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if got := accepted.Load(); got != dailyLimit {
		t.Fatalf("admitted %d of 40 concurrent reservations on %s, want %d", got, day1.Format("2006-01-02"), dailyLimit)
	}

	// A restarted store reuses the persisted counter instead of starting from zero.
	restarted := scriptedPostgresStore(pool, clock)
	if used, err := restarted.usedAtDatabaseTime(ctx, provider); err != nil || used != dailyLimit {
		t.Fatalf("used after restart at %s = (%d,%v), want (%d,nil)", day1.Format("2006-01-02 15:04:05"), used, err, dailyLimit)
	}
	if ok, err := reserveScriptedDaily(ctx, restarted, provider, dailyLimit); err != nil || ok {
		t.Fatalf("restarted store admitted beyond the daily limit: (%v,%v)", ok, err)
	}

	// The next UTC day of the database clock starts a fresh count and leaves the old one intact.
	clock.set(day2)
	if ok, err := reserveScriptedDaily(ctx, restarted, provider, dailyLimit); err != nil || !ok {
		t.Fatalf("first reservation on %s = (%v,%v), want (true,nil)", day2.Format("2006-01-02"), ok, err)
	}
	if used, err := restarted.usedAtDatabaseTime(ctx, provider); err != nil || used != 1 {
		t.Fatalf("used on %s = (%d,%v), want (1,nil)", day2.Format("2006-01-02"), used, err)
	}
	if used, err := restarted.Used(ctx, provider, utcDay(day1)); err != nil || used != dailyLimit {
		t.Fatalf("used on %s = (%d,%v), want (%d,nil)", day1.Format("2006-01-02"), used, err, dailyLimit)
	}
}
