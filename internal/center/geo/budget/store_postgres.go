package budget

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is the subset of the pgx pool or transaction the store needs, so tests can substitute a fake.
type DB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// PostgresStore keeps the daily counts in geo_provider_usage, so a restart does not reset a quota.
type PostgresStore struct {
	db DB
	// databaseNow is an internal test seam; nil reads the real PostgreSQL clock_timestamp().
	databaseNow func(context.Context, DB) (time.Time, error)
}

// NewPostgresStore wraps db; the caller owns the pool and its lifetime.
func NewPostgresStore(db DB) *PostgresStore {
	return &PostgresStore{db: db}
}

// Add increments the day's count atomically with an upsert and returns the new total.
func (s *PostgresStore) Add(ctx context.Context, provider string, day time.Time, n int) (int, error) {
	var total int
	err := s.db.QueryRow(ctx, `INSERT INTO geo_provider_usage(provider, day, requests) VALUES ($1, $2::date, $3)
		ON CONFLICT (provider, day) DO UPDATE SET requests = geo_provider_usage.requests + EXCLUDED.requests
		RETURNING requests`, provider, day.UTC(), n).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("add geolocation usage: %w", err)
	}
	return total, nil
}

// Reserve atomically counts a request only when daily, minute, and provider cooldown limits allow it.
func (s *PostgresStore) Reserve(ctx context.Context, provider string, day, minute, now time.Time, dailyLimit, minuteLimit int) (bool, error) {
	return reserve(ctx, s.db, Reservation{Provider: provider, Day: day, Minute: minute, Now: now,
		DailyLimit: dailyLimit, MinuteLimit: minuteLimit})
}

func reserve(ctx context.Context, db DB, reservation Reservation) (bool, error) {
	var counted int
	err := db.QueryRow(ctx, `INSERT INTO geo_provider_usage(provider,day,requests,minute_start,minute_requests,next_request_at,lease_token)
SELECT $1,$2::date,1,$3,1,CASE WHEN $7::boolean THEN $4::timestamptz + make_interval(secs => $8::double precision / 1000000.0) ELSE NULL::timestamptz END,NULLIF($9::text,'')
WHERE $5>=0 AND ($5=0 OR $5>=1)
	AND $6>=0 AND ($6=0 OR $6>=1)
	AND (NOT $7::boolean OR (SELECT coalesce(max(next_request_at),'-infinity'::timestamptz) FROM geo_provider_usage WHERE provider=$1)<=$4::timestamptz)
	AND (SELECT coalesce(max(blocked_until),'-infinity'::timestamptz) FROM geo_provider_usage WHERE provider=$1)<=$4::timestamptz
ON CONFLICT(provider,day) DO UPDATE SET
	requests=geo_provider_usage.requests+1,
	minute_requests=CASE WHEN geo_provider_usage.minute_start=$3 THEN geo_provider_usage.minute_requests+1 ELSE 1 END,
	minute_start=$3,
	next_request_at=CASE WHEN $7::boolean THEN $4::timestamptz + make_interval(secs => $8::double precision / 1000000.0) ELSE geo_provider_usage.next_request_at END,
	lease_token=CASE WHEN $7::boolean THEN NULLIF($9::text,'') ELSE geo_provider_usage.lease_token END
WHERE $5>=0 AND ( $5=0 OR geo_provider_usage.requests < $5 )
	AND $6>=0 AND ( $6=0 OR geo_provider_usage.minute_start<>$3 OR geo_provider_usage.minute_requests<$6 )
	AND (NOT $7::boolean OR coalesce(geo_provider_usage.next_request_at,'-infinity'::timestamptz)<=$4::timestamptz)
	AND (SELECT coalesce(max(blocked_until),'-infinity'::timestamptz) FROM geo_provider_usage WHERE provider=$1)<=$4::timestamptz
	RETURNING requests`, reservation.Provider, reservation.Day.UTC(), reservation.Minute.UTC(), reservation.Now.UTC(),
		reservation.DailyLimit, reservation.MinuteLimit, reservation.MinuteWindow, reservation.MinimumInterval.Microseconds(), reservation.LeaseToken).Scan(&counted)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reserve geolocation usage: %w", err)
	}
	return true, nil
}

// ReserveMany counts related quotas in one PostgreSQL transaction, rolling back all dimensions on any refusal.
func (s *PostgresStore) ReserveMany(ctx context.Context, reservations []Reservation) (bool, error) {
	if len(reservations) == 0 {
		return true, nil
	}
	starter, ok := s.db.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return false, errors.New("geolocation budget database does not support transactions")
	}
	ordered := append([]Reservation(nil), reservations...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Provider == ordered[j].Provider {
			return ordered[i].Day.Before(ordered[j].Day)
		}
		return ordered[i].Provider < ordered[j].Provider
	})
	tx, err := starter.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin geolocation budget reservation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, reservation := range ordered {
		allowed, reserveErr := reserve(ctx, tx, reservation)
		if reserveErr != nil {
			return false, reserveErr
		}
		if !allowed {
			return false, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit geolocation budget reservation: %w", err)
	}
	return true, nil
}

// BlockUntil persists provider supplied cooldown windows across restarts and UTC day changes.
func (s *PostgresStore) BlockUntil(ctx context.Context, provider string, now, until time.Time) error {
	return blockUntil(ctx, s.db, provider, now, until)
}

func blockUntil(ctx context.Context, db DB, provider string, now, until time.Time) error {
	_, err := db.Exec(ctx, `INSERT INTO geo_provider_usage(provider,day,blocked_until)
VALUES($1,$2::date,$3)
ON CONFLICT(provider,day) DO UPDATE SET blocked_until=GREATEST(COALESCE(geo_provider_usage.blocked_until,EXCLUDED.blocked_until),EXCLUDED.blocked_until)`,
		provider, utcDay(now), until.UTC())
	if err != nil {
		return fmt.Errorf("persist geolocation provider cooldown: %w", err)
	}
	return nil
}

// readDatabaseTime returns one authoritative database instant in UTC.
func (s *PostgresStore) readDatabaseTime(ctx context.Context, db DB) (time.Time, error) {
	if s.databaseNow != nil {
		now, err := s.databaseNow(ctx, db)
		if err != nil {
			return time.Time{}, fmt.Errorf("read geolocation database clock: %w", err)
		}
		return now.UTC(), nil
	}
	var now time.Time
	if err := db.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read geolocation database clock: %w", err)
	}
	return now.UTC(), nil
}

// beginLocked starts a transaction and takes transaction-scoped provider locks in sorted order.
// Callers must read the database clock only after it returns, so the instant cannot predate a lock wait.
func (s *PostgresStore) beginLocked(ctx context.Context, providers []string) (pgx.Tx, error) {
	starter, ok := s.db.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return nil, errors.New("geolocation budget database does not support transactions")
	}
	locks := append([]string(nil), providers...)
	sort.Strings(locks)
	tx, err := starter.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin geolocation database-clock transaction: %w", err)
	}
	for i, provider := range locks {
		if i > 0 && locks[i-1] == provider {
			continue
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('geo-budget:'||$1::text, 0))`, provider); err != nil {
			_ = tx.Rollback(ctx)
			return nil, fmt.Errorf("lock geolocation provider %q: %w", provider, err)
		}
	}
	return tx, nil
}

// reserveAtDatabaseTime counts every dimension at one database instant read under the provider locks,
// together with the shared minute allowances persisted at that moment.
// Any refusal or error rolls back all dimensions. It orders admission only, not network arrival.
func (s *PostgresStore) reserveAtDatabaseTime(ctx context.Context, providers []string, build func(time.Time, map[string]int) []Reservation) (bool, error) {
	if len(providers) == 0 {
		return true, nil
	}
	tx, err := s.beginLocked(ctx, providers)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now, err := s.readDatabaseTime(ctx, tx)
	if err != nil {
		return false, err
	}
	allowances, err := readAllowances(ctx, tx, providers, now)
	if err != nil {
		return false, err
	}
	reservations := build(now, allowances)
	sort.Slice(reservations, func(i, j int) bool { return reservations[i].Provider < reservations[j].Provider })
	for _, reservation := range reservations {
		allowed, reserveErr := reserve(ctx, tx, reservation)
		if reserveErr != nil {
			return false, reserveErr
		}
		if !allowed {
			return false, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit geolocation budget reservation: %w", err)
	}
	return true, nil
}

// readAllowances reads the shared minute allowances inside the caller's locked reservation transaction.
func readAllowances(ctx context.Context, tx DB, providers []string, now time.Time) (map[string]int, error) {
	allowances := make(map[string]int, len(providers))
	window := reservationDay(now, Limit{MinuteWindow: true})
	for _, provider := range providers {
		stored, err := readAllowance(ctx, tx, provider, window)
		if err != nil {
			return nil, err
		}
		if stored != nil {
			allowances[provider] = *stored
		}
	}
	return allowances, nil
}

// blockAtDatabaseTime persists a cooldown whose start, UTC day and deadline all come from one locked database instant.
func (s *PostgresStore) blockAtDatabaseTime(ctx context.Context, provider string, ttl time.Duration) error {
	tx, err := s.beginLocked(ctx, []string{provider})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now, err := s.readDatabaseTime(ctx, tx)
	if err != nil {
		return err
	}
	if err := blockUntil(ctx, tx, provider, now, now.Add(ttl)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit geolocation provider cooldown: %w", err)
	}
	return nil
}

// joinAllowanceAtDatabaseTime keeps the lowest per-minute allowance any source has brought to a window provider
// and returns it. Lowering it also blocks the window for one minute, so sends at the higher rate age out first.
func (s *PostgresStore) joinAllowanceAtDatabaseTime(ctx context.Context, provider string, perMinute int) (int, error) {
	tx, err := s.beginLocked(ctx, []string{provider})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	day := reservationDay(time.Time{}, Limit{MinuteWindow: true})
	stored, err := readAllowance(ctx, tx, provider, day)
	if err != nil {
		return 0, err
	}
	if stored != nil && *stored <= perMinute {
		return *stored, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO geo_provider_usage(provider,day,minute_allowance) VALUES($1,$2::date,$3)
ON CONFLICT(provider,day) DO UPDATE SET minute_allowance=EXCLUDED.minute_allowance`,
		provider, day, perMinute); err != nil {
		return 0, fmt.Errorf("persist geolocation minute allowance: %w", err)
	}
	if stored != nil {
		if err := s.blockForOneMinute(ctx, tx, provider, day); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit geolocation minute allowance: %w", err)
	}
	if stored != nil {
		slog.Warn("geolocation allowance lowered for every source sharing the ledger",
			"provider", provider, "from_per_minute", *stored, "to_per_minute", perMinute)
	}
	return perMinute, nil
}

// readAllowance returns nil when no source has joined yet.
func readAllowance(ctx context.Context, db DB, provider string, day time.Time) (*int, error) {
	var stored *int
	err := db.QueryRow(ctx, `SELECT minute_allowance FROM geo_provider_usage WHERE provider=$1 AND day=$2::date`,
		provider, day).Scan(&stored)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read geolocation minute allowance: %w", err)
	}
	return stored, nil
}

// blockForOneMinute blocks the window row from the database instant; it never shortens a longer block.
func (s *PostgresStore) blockForOneMinute(ctx context.Context, db DB, provider string, day time.Time) error {
	now, err := s.readDatabaseTime(ctx, db)
	if err != nil {
		return err
	}
	return blockUntil(ctx, db, provider, day, now.Add(time.Minute))
}

// releaseAtDatabaseTime ends the lease named by token and restarts the pacing interval from the database instant.
// A peer may have lowered the shared allowance while the request was in flight, so under the provider lock the
// interval is the longer of the spacing captured at admission and the spacing of the allowance persisted now.
// The lock, clock, allowance and update are one transaction.
func (s *PostgresStore) releaseAtDatabaseTime(ctx context.Context, provider, token string, interval time.Duration) error {
	tx, err := s.beginLocked(ctx, []string{provider})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now, err := s.readDatabaseTime(ctx, tx)
	if err != nil {
		return err
	}
	allowance, err := readAllowance(ctx, tx, provider, reservationDay(now, Limit{MinuteWindow: true}))
	if err != nil {
		return err
	}
	if allowance != nil {
		interval = max(interval, pacingInterval(*allowance))
	}
	if _, err := tx.Exec(ctx, `UPDATE geo_provider_usage
SET next_request_at=$3::timestamptz + make_interval(secs => $4::double precision / 1000000.0), lease_token=NULL
WHERE provider=$1 AND lease_token=$2`, provider, token, now, interval.Microseconds()); err != nil {
		return fmt.Errorf("release geolocation provider lease: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit geolocation provider lease release: %w", err)
	}
	return nil
}

// extendAtDatabaseTime pushes the expiry of the lease named by token to at least hold after the database instant.
// It returns ErrLeaseLost when no row holds the token, so a stale extension is never reported as success.
func (s *PostgresStore) extendAtDatabaseTime(ctx context.Context, provider, token string, hold time.Duration) error {
	now, err := s.readDatabaseTime(ctx, s.db)
	if err != nil {
		return err
	}
	tag, err := s.db.Exec(ctx, `UPDATE geo_provider_usage
SET next_request_at=GREATEST(next_request_at, $3::timestamptz + make_interval(secs => $4::double precision / 1000000.0))
WHERE provider=$1 AND lease_token=$2`, provider, token, now, hold.Microseconds())
	if err != nil {
		return fmt.Errorf("extend geolocation provider lease: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Another holder took over: nothing was extended, and the caller must not rely on it.
		return ErrLeaseLost
	}
	return nil
}

// pacingState is what the two pacing rows hold at one database instant.
type pacingState struct {
	blocked                                  bool
	requests, minuteRequests, windowRequests int
	allowance                                *int
	next                                     *time.Time
}

// wait reports when the slot reopens. A cooldown or the daily cap is not waitable. A full calendar minute is,
// because at low rates the request holding the slot also fills it, and it turns over within a minute.
func (s pacingState) wait(query pacingQuery, now time.Time) (time.Duration, bool) {
	if s.blocked || exhausted(s.requests, query.dailyCeiling) {
		return 0, false
	}
	var delay time.Duration
	if s.next != nil {
		delay = max(s.next.Sub(now), 0)
	}
	if exhausted(s.minuteRequests, query.minuteLimit) || exhausted(s.windowRequests, s.windowLimit(query.windowLimit)) {
		delay = max(delay, now.Truncate(time.Minute).Add(time.Minute).Sub(now))
	}
	return delay, true
}

// windowLimit is the lower of the configured limit and the shared allowance.
func (s pacingState) windowLimit(configured int) int {
	if s.allowance != nil && (configured == 0 || *s.allowance < configured) {
		return *s.allowance
	}
	return configured
}

// exhausted treats a zero limit as unlimited.
func exhausted(used, limit int) bool { return limit != 0 && used >= limit }

// pacingAtDatabaseTime reads, in one statement without locks, why a reservation would be refused now.
func (s *PostgresStore) pacingAtDatabaseTime(ctx context.Context, query pacingQuery) (time.Duration, bool, error) {
	now, err := s.readDatabaseTime(ctx, s.db)
	if err != nil {
		return 0, false, err
	}
	var state pacingState
	if err := s.db.QueryRow(ctx, `SELECT coalesce(bool_or(blocked_until > $3::timestamptz), false),
	coalesce(max(requests) FILTER (WHERE provider=$1 AND day=$4::date), 0),
	coalesce(max(minute_requests) FILTER (WHERE provider=$1 AND day=$4::date AND minute_start=$5::timestamptz), 0),
	coalesce(max(minute_requests) FILTER (WHERE provider=$2 AND day=$6::date AND minute_start=$5::timestamptz), 0),
	max(minute_allowance) FILTER (WHERE provider=$2 AND day=$6::date),
	max(next_request_at) FILTER (WHERE provider=$2)
FROM geo_provider_usage WHERE provider IN ($1,$2)`, query.provider, query.window, now, utcDay(now),
		now.Truncate(time.Minute), reservationDay(now, Limit{MinuteWindow: true})).
		Scan(&state.blocked, &state.requests, &state.minuteRequests, &state.windowRequests, &state.allowance,
			&state.next); err != nil {
		return 0, false, fmt.Errorf("read geolocation pacing state: %w", err)
	}
	delay, waitable := state.wait(query, now)
	return delay, waitable, nil
}

// usedAtDatabaseTime reads today's count where today is the UTC day of the database clock.
func (s *PostgresStore) usedAtDatabaseTime(ctx context.Context, provider string) (int, error) {
	now, err := s.readDatabaseTime(ctx, s.db)
	if err != nil {
		return 0, err
	}
	return s.Used(ctx, provider, utcDay(now))
}

// Used returns the day's count, or zero when no request was counted that day.
func (s *PostgresStore) Used(ctx context.Context, provider string, day time.Time) (int, error) {
	var total int
	err := s.db.QueryRow(ctx, `SELECT coalesce((SELECT requests FROM geo_provider_usage WHERE provider=$1 AND day=$2::date), 0)`,
		provider, day.UTC()).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("read geolocation usage: %w", err)
	}
	return total, nil
}
