package geo

import (
	"context"
	"errors"
	"time"

	"github.com/jooservices/speedtest/internal/center/geo/budget"
)

const backgroundReserve = 0.2

const (
	freeIPAPIWindowKey    = "freeipapi-window"
	freeIPAPIMaxPerMinute = 60
)

func freeIPAPIMinuteLimit(configured int) int {
	if configured == 0 || configured > freeIPAPIMaxPerMinute {
		return freeIPAPIMaxPerMinute
	}
	return configured
}

type providerPurposeKey struct{}

func withProviderPurpose(ctx context.Context, purpose budget.Purpose) context.Context {
	return context.WithValue(ctx, providerPurposeKey{}, purpose)
}

func providerPurpose(ctx context.Context) budget.Purpose {
	purpose, ok := ctx.Value(providerPurposeKey{}).(budget.Purpose)
	if !ok {
		return budget.Background
	}
	return purpose
}

// NewBudgetBroker builds the documented per-provider quota policy over a durable store.
func NewBudgetBroker(cfg ProviderConfig, store budget.Store) (*budget.Broker, error) {
	freeIPAPILimit := freeIPAPIMinuteLimit(cfg.FreeIPAPIRequestsPerMinute)
	limits := map[string]budget.Limit{
		"ip-api":        {PerMinute: cfg.IPAPIRequestsPerMinute, PerDay: cfg.IPAPIRequestsPerDay},
		"ip-api-batch":  {PerMinute: 15, MinuteWindow: true},
		"ipinfo-lite":   {PerMinute: cfg.IPInfoRequestsPerMinute, PerDay: cfg.IPInfoRequestsPerDay},
		"ipwho":         {PerMinute: cfg.IPWhoRequestsPerMinute, PerDay: cfg.IPWhoRequestsPerDay},
		"ipapi-co":      {PerMinute: cfg.IPAPICoRequestsPerMinute, PerDay: cfg.IPAPICoRequestsPerDay},
		"ipgeolocation": {PerMinute: cfg.IPGeoRequestsPerMinute, PerDay: cfg.IPGeoRequestsPerDay},
		// Only the two freeipapi rows opt into the shared database clock; every other provider keeps process-clock semantics.
		// The database clock orders admission across processes; the transport lease allows one request in flight and
		// spaces the next from its completion. It does not bound when a timed-out, abandoned request still arrives.
		"freeipapi": {PerMinute: freeIPAPILimit, PerDay: cfg.FreeIPAPIRequestsPerDay, DatabaseClock: true},
		// Keep the cross-process pacing state across midnight without changing the per-day usage row.
		freeIPAPIWindowKey: {PerMinute: freeIPAPILimit, MinuteWindow: true, DatabaseClock: true},
		"geojs":            {PerMinute: cfg.GeoJSRequestsPerMinute, PerDay: cfg.GeoJSRequestsPerDay},
		"ripestat":         {PerMinute: cfg.RIPEStatRequestsPerMinute, PerDay: cfg.RIPEStatRequestsPerDay},
	}
	return budget.New(limits, store, backgroundReserve)
}

type budgetedFallback struct {
	provider Fallback
	// wait is a test seam; nil sleeps on a real timer.
	wait func(context.Context, time.Duration) error
}

func (p budgetedFallback) Source() string { return p.provider.Source() }

func (p budgetedFallback) Lookup(ctx context.Context, ip string) (Location, error) {
	return p.LookupFor(ctx, ip, budget.Background)
}

// LookupFor waits out a pacing refusal, which only a context from withPacingWait receives. The wait sits outside
// the provider call, so it holds no database lock and does not spend the request timeout.
func (p budgetedFallback) LookupFor(ctx context.Context, ip string, purpose budget.Purpose) (Location, error) {
	ctx = withProviderPurpose(ctx, purpose)
	wait := p.wait
	if wait == nil {
		wait = sleepContext
	}
	var waited time.Duration
	for waits := 0; ; waits++ {
		location, err := p.provider.Lookup(ctx, ip)
		var pacing *pacingRefusal
		if !errors.As(err, &pacing) || waits == maxPacingWaits || pacing.delay > maxPacingWaitTotal-waited {
			return location, err
		}
		waited += pacing.delay
		if err := wait(ctx, pacing.delay); err != nil {
			return Location{}, err
		}
	}
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// The bounds of one lookup's waiting. The total covers one slot at 1/min (60.01s); contention beyond either
// bound is an ordinary refusal.
const (
	maxPacingWaits     = 5
	maxPacingWaitTotal = 65 * time.Second
)

type pacingWaitKey struct{}

func withPacingWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, pacingWaitKey{}, true)
}

func pacingWaitRequested(ctx context.Context) bool {
	requested, _ := ctx.Value(pacingWaitKey{}).(bool)
	return requested
}

// pacingRefusal is a refusal caused only by the shared pacing slot, which reopens after delay.
type pacingRefusal struct{ delay time.Duration }

func (*pacingRefusal) Error() string { return ErrBudgetExhausted.Error() }

func (*pacingRefusal) Unwrap() error { return ErrBudgetExhausted }

func budgetProviders(providers []Fallback, broker *budget.Broker) []Fallback {
	if broker == nil {
		return providers
	}
	wrapped := make([]Fallback, len(providers))
	for i, provider := range providers {
		wrapped[i] = budgetedFallback{provider: provider}
	}
	return wrapped
}
