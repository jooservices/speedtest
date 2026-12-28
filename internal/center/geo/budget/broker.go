package budget

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"
)

// Purpose says who asks: Interactive calls may use the whole daily budget, Background calls only the part not reserved.
type Purpose int

const (
	Interactive Purpose = iota
	Background
)

// Limit is a provider's free quota; zero means "no limit of that kind".
// DatabaseClock opts the provider into admission and cooldown timed by one PostgreSQL clock reading taken under a
// provider lock. It orders admission only; it does not guarantee when a request reaches the provider's network.
type Limit struct {
	PerMinute, PerDay int
	MinuteWindow      bool
	DatabaseClock     bool
}

// Reservation is one quota dimension in an atomic multi-provider reservation.
type Reservation struct {
	Provider                string
	Day, Minute, Now        time.Time
	DailyLimit, MinuteLimit int
	MinuteWindow            bool
	MinimumInterval         time.Duration
	// LeaseToken marks the pacing row as held by one in-flight request; empty takes no lease.
	LeaseToken string
}

// MultiReserver atomically reserves multiple provider dimensions or none.
type MultiReserver interface {
	ReserveMany(context.Context, []Reservation) (bool, error)
}

// Usage is the safe operator view of one provider's persisted daily budget.
type Usage struct {
	RequestsToday int
	DailyBudget   int
}

// Store keeps the daily counts; Add increases the count of the UTC day by n and returns the new total.
type Store interface {
	Used(ctx context.Context, provider string, day time.Time) (int, error)
	Reserve(ctx context.Context, provider string, day, minute, now time.Time, dailyLimit, minuteLimit int) (bool, error)
	BlockUntil(ctx context.Context, provider string, now, until time.Time) error
}

// ErrUnknownProvider is returned for a provider that has no configured limit entry.
var ErrUnknownProvider = errors.New("unknown geolocation provider")

// ErrLeaseLost is returned by Extend when another holder already took the pacing window over.
var ErrLeaseLost = errors.New("geolocation provider lease is no longer held")

// Broker decides before each geolocation call whether it may be sent.
type Broker struct {
	limits  map[string]Limit
	store   Store
	reserve float64
	now     func() time.Time
}

// New validates the configuration; reserve is the fraction of each day's budget kept back from Background calls.
func New(limits map[string]Limit, store Store, reserve float64) (*Broker, error) {
	if store == nil {
		return nil, errors.New("geolocation budget store is required")
	}
	if !(reserve >= 0 && reserve < 1) {
		return nil, fmt.Errorf("geolocation background reserve %v must be in [0,1)", reserve)
	}
	for provider, limit := range limits {
		if limit.PerMinute < 0 || limit.PerDay < 0 {
			return nil, fmt.Errorf("geolocation limit for provider %q must not be negative", provider)
		}
	}
	return &Broker{
		limits:  maps.Clone(limits),
		store:   store,
		reserve: reserve,
		now:     time.Now,
	}, nil
}

// WithClock replaces the time source; it exists so tests can move time without sleeping.
func (b *Broker) WithClock(now func() time.Time) *Broker {
	b.now = now
	return b
}

// Allow decides whether one more request to provider may be sent now and, when it says yes, counts it.
// A refused call is never counted, and a store error counts nothing.
func (b *Broker) Allow(ctx context.Context, provider string, p Purpose) (bool, error) {
	limit, known := b.limits[provider]
	if !known {
		return false, ErrUnknownProvider
	}
	if limit.DatabaseClock {
		return b.allowDatabaseClock(ctx, p, provider)
	}
	now := b.now().UTC()
	if limit.MinuteWindow {
		store, ok := b.store.(MultiReserver)
		if !ok {
			return false, errors.New("geolocation budget store does not support atomic minute windows")
		}
		return store.ReserveMany(ctx, []Reservation{b.reservation(provider, limit, now, p)})
	}
	return b.store.Reserve(ctx, provider, reservationDay(now, limit), now.Truncate(time.Minute), now, b.dailyCeiling(limit.PerDay, p), limit.PerMinute)
}

// AllowTogether counts multiple related provider dimensions in one transaction.
// It fails closed when the configured store cannot make the reservation atomic.
func (b *Broker) AllowTogether(ctx context.Context, p Purpose, providers ...string) (bool, error) {
	store, ok := b.store.(MultiReserver)
	if !ok {
		return false, errors.New("geolocation budget store does not support atomic multi-reservations")
	}
	for _, provider := range providers {
		if b.limits[provider].DatabaseClock {
			return b.allowDatabaseClock(ctx, p, providers...)
		}
	}
	now := b.now().UTC()
	reservations := make([]Reservation, 0, len(providers))
	seen := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		if _, duplicate := seen[provider]; duplicate {
			return false, fmt.Errorf("duplicate geolocation provider reservation %q", provider)
		}
		seen[provider] = struct{}{}
		limit, known := b.limits[provider]
		if !known {
			return false, ErrUnknownProvider
		}
		reservations = append(reservations, b.reservation(provider, limit, now, p))
	}
	return store.ReserveMany(ctx, reservations)
}

func (b *Broker) reservation(provider string, limit Limit, now time.Time, purpose Purpose) Reservation {
	interval := time.Duration(0)
	if limit.MinuteWindow {
		interval = pacingInterval(limit.PerMinute)
	}
	return Reservation{Provider: provider, Day: reservationDay(now, limit), Minute: now.Truncate(time.Minute), Now: now,
		DailyLimit: b.dailyCeiling(limit.PerDay, purpose), MinuteLimit: limit.PerMinute,
		MinuteWindow: limit.MinuteWindow, MinimumInterval: interval}
}

// pacingInterval is the spacing that keeps a window at perMinute requests per minute; zero means unpaced.
// Reservation and lease release share it, so a lease restores the spacing admission would have applied.
func pacingInterval(perMinute int) time.Duration {
	if perMinute <= 0 {
		return 0
	}
	return time.Minute/time.Duration(perMinute) + 10*time.Millisecond
}

// ObserveQuota persists a provider cooldown when its response exhausts the advertised window or returns 429.
func (b *Broker) ObserveQuota(ctx context.Context, provider string, remaining int, ttl time.Duration, status int) error {
	if _, known := b.limits[provider]; !known {
		return ErrUnknownProvider
	}
	ttl, cooling := Cooldown(remaining, ttl, status)
	if !cooling {
		return nil
	}
	if b.limits[provider].DatabaseClock {
		store, err := b.databaseClock()
		if err != nil {
			return err
		}
		return store.blockAtDatabaseTime(ctx, provider, ttl)
	}
	now := b.now().UTC()
	return b.store.BlockUntil(ctx, provider, now, now.Add(ttl))
}

// Cooldown reports whether a response starts a provider cooldown, and for how long; ttl <= 0 means one minute.
func Cooldown(remaining int, ttl time.Duration, status int) (time.Duration, bool) {
	if remaining != 0 && status != 429 {
		return 0, false
	}
	if ttl <= 0 {
		ttl = time.Minute
	}
	return ttl, true
}

// Remaining returns how many more requests today the provider may get for the purpose; -1 means unlimited.
func (b *Broker) Remaining(ctx context.Context, provider string, p Purpose) (int, error) {
	limit, known := b.limits[provider]
	if !known {
		return 0, ErrUnknownProvider
	}
	if limit.PerDay == 0 {
		return -1, nil
	}
	ceiling := b.dailyCeiling(limit.PerDay, p)
	if ceiling < 0 {
		return 0, nil
	}
	used, err := b.used(ctx, provider, limit)
	if err != nil {
		return 0, err
	}
	return max(ceiling-used, 0), nil
}

// Usage reports the durable count and configured daily cap without exposing store details.
func (b *Broker) Usage(ctx context.Context, provider string) (Usage, error) {
	limit, known := b.limits[provider]
	if !known {
		return Usage{}, ErrUnknownProvider
	}
	used, err := b.used(ctx, provider, limit)
	if err != nil {
		return Usage{}, err
	}
	return Usage{RequestsToday: used, DailyBudget: limit.PerDay}, nil
}

// takeMinuteSlot records now when fewer than perMinute requests happened in the last minute.
// The slot is taken before the store call so concurrent callers cannot all pass the same check.
// dailyCeiling is the most requests of the day the purpose may use. Anything other than Interactive
// gets the reduced share, so an unknown purpose fails towards the stricter limit.
func (b *Broker) dailyCeiling(perDay int, p Purpose) int {
	if perDay == 0 {
		return 0
	}
	if p == Interactive {
		return perDay
	}
	// The epsilon absorbs binary rounding, for example 0.29 * 100 is 28.999... and would lose a request.
	ceiling := int(math.Floor(float64(perDay)*(1-b.reserve) + 1e-9))
	if ceiling == 0 {
		return -1
	}
	return ceiling
}

// PacingDelay reports how long until the pacing slot and the calendar minute both reopen, by the database clock.
// waitable is false when a cooldown or the daily quota also refuses. It reserves nothing.
func (b *Broker) PacingDelay(ctx context.Context, purpose Purpose, provider, window string) (time.Duration, bool, error) {
	store, err := b.databaseClock()
	if err != nil {
		return 0, false, err
	}
	limit, known := b.limits[provider]
	paced, windowKnown := b.limits[window]
	if !known || !windowKnown {
		return 0, false, ErrUnknownProvider
	}
	return store.pacingAtDatabaseTime(ctx, pacingQuery{
		provider: provider, window: window, dailyCeiling: b.dailyCeiling(limit.PerDay, purpose),
		minuteLimit: limit.PerMinute, windowLimit: paced.PerMinute,
	})
}

type pacingQuery struct {
	provider, window                       string
	dailyCeiling, minuteLimit, windowLimit int
}

// databaseClockStore is implemented by stores that can lock a provider and read one database instant in a transaction.
// It is unexported on purpose: stores without it fail closed for database-clock providers.
// The guarantee covers admission ordering, not when a request reaches the provider's network.
type databaseClockStore interface {
	joinAllowanceAtDatabaseTime(ctx context.Context, provider string, perMinute int) (int, error)
	releaseAtDatabaseTime(ctx context.Context, provider, token string, interval time.Duration) error
	extendAtDatabaseTime(ctx context.Context, provider, token string, hold time.Duration) error
	reserveAtDatabaseTime(ctx context.Context, providers []string, build func(now time.Time, allowances map[string]int) []Reservation) (bool, error)
	blockAtDatabaseTime(ctx context.Context, provider string, ttl time.Duration) error
	usedAtDatabaseTime(ctx context.Context, provider string) (int, error)
	pacingAtDatabaseTime(ctx context.Context, query pacingQuery) (time.Duration, bool, error)
}

func (b *Broker) databaseClock() (databaseClockStore, error) {
	store, ok := b.store.(databaseClockStore)
	if !ok {
		return nil, errors.New("geolocation budget store does not support the database clock required by this provider")
	}
	return store, nil
}

// Lease is the pacing window held for one request in flight. Once another holder took over, Release does nothing
// and Extend extends nothing and reports ErrLeaseLost.
type Lease struct {
	// Release starts the minimum interval at completion.
	Release func(context.Context) error
	// Extend keeps the window held for at least d from now; it never shortens the lease.
	Extend func(ctx context.Context, d time.Duration) error
}

// Acquire reserves provider and its pacing window together and holds the window for one request in flight.
// A holder that never releases blocks every peer until the lease expires: hold plus the minimum interval,
// or later when extended.
func (b *Broker) Acquire(ctx context.Context, purpose Purpose, hold time.Duration, provider, window string) (Lease, bool, error) {
	store, err := b.databaseClock()
	if err != nil {
		return Lease{}, false, err
	}
	token := rand.Text()
	var interval time.Duration
	allowed, err := b.reserveDatabaseClock(ctx, purpose, func(reservation *Reservation) {
		if reservation.Provider == window {
			interval = reservation.MinimumInterval
			// Saturate: a wrapped sum would expire the lease in the past and admit a second request.
			reservation.MinimumInterval += min(hold, math.MaxInt64-interval)
			reservation.LeaseToken = token
		}
	}, provider, window)
	if err != nil || !allowed {
		return Lease{}, false, err
	}
	return Lease{
		Release: func(ctx context.Context) error {
			return store.releaseAtDatabaseTime(ctx, window, token, interval)
		},
		Extend: func(ctx context.Context, d time.Duration) error {
			return store.extendAtDatabaseTime(ctx, window, token, d)
		},
	}, true, nil
}

// allowDatabaseClock reserves every dimension at one database instant read after the provider locks are held.
func (b *Broker) allowDatabaseClock(ctx context.Context, purpose Purpose, providers ...string) (bool, error) {
	return b.reserveDatabaseClock(ctx, purpose, func(*Reservation) {}, providers...)
}

func (b *Broker) reserveDatabaseClock(ctx context.Context, purpose Purpose, adjust func(*Reservation), providers ...string) (bool, error) {
	store, err := b.databaseClock()
	if err != nil {
		return false, err
	}
	limits, err := b.databaseClockLimits(providers)
	if err != nil {
		return false, err
	}
	if err := joinAllowances(ctx, store, limits); err != nil {
		return false, err
	}
	return store.reserveAtDatabaseTime(ctx, providers, func(now time.Time, allowances map[string]int) []Reservation {
		now = now.UTC()
		reservations := make([]Reservation, 0, len(providers))
		for _, provider := range providers {
			// A peer may have lowered the shared floor since the join committed; the value read under the
			// provider lock decides this admission and the spacing a lease restores on completion.
			limit := limits[provider]
			if allowance, joined := allowances[provider]; joined && limit.MinuteWindow && limit.PerMinute > 0 {
				limit.PerMinute = min(limit.PerMinute, allowance)
			}
			reservation := b.reservation(provider, limit, now, purpose)
			adjust(&reservation)
			reservations = append(reservations, reservation)
		}
		return reservations
	})
}

// databaseClockLimits resolves each requested provider once and requires every one to use the database clock.
func (b *Broker) databaseClockLimits(providers []string) (map[string]Limit, error) {
	limits := make(map[string]Limit, len(providers))
	for _, provider := range providers {
		if _, duplicate := limits[provider]; duplicate {
			return nil, fmt.Errorf("duplicate geolocation provider reservation %q", provider)
		}
		limit, known := b.limits[provider]
		if !known {
			return nil, ErrUnknownProvider
		}
		if !limit.DatabaseClock {
			return nil, errors.New("geolocation reservation mixes database-clock and process-clock providers")
		}
		limits[provider] = limit
	}
	return limits, nil
}

// joinAllowances lowers each paced window to the shared allowance. It commits on its own,
// so a source counts even when its reservation is then refused. The reservation reads the allowance
// again under its lock, because a peer can lower it between the two transactions.
func joinAllowances(ctx context.Context, store databaseClockStore, limits map[string]Limit) error {
	for provider, limit := range limits {
		if !limit.MinuteWindow || limit.PerMinute == 0 {
			continue
		}
		allowance, err := store.joinAllowanceAtDatabaseTime(ctx, provider, limit.PerMinute)
		if err != nil {
			return err
		}
		limit.PerMinute = allowance
		limits[provider] = limit
	}
	return nil
}

func (b *Broker) used(ctx context.Context, provider string, limit Limit) (int, error) {
	if store, ok := b.store.(databaseClockStore); limit.DatabaseClock && ok {
		return store.usedAtDatabaseTime(ctx, provider)
	}
	// A compatibility store can still report its read-only usage. It cannot
	// admit database-clock providers or persist their cooldowns.
	return b.store.Used(ctx, provider, utcDay(b.now()))
}

func reservationDay(now time.Time, limit Limit) time.Time {
	if limit.MinuteWindow {
		return time.Date(1, time.January, 1, 0, 0, 0, 0, time.UTC)
	}
	return utcDay(now)
}

// utcDay returns midnight UTC of the day containing t, the key the daily counts are stored under.
func utcDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}
