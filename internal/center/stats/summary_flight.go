package stats

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// summaryFlights lets equivalent relative-window Summary calls share one
// computation. Calls are equivalent when engine, ISP text, node and ISP scopes
// and the current/previous window lengths match exactly and the window end falls
// in the same absolute TTL step (the rule dashboard.Cached already uses), so
// shared data is never older than one step. Failed or cancelled computations are
// never kept. The computation is detached from any single caller and cancelled
// when its last waiter leaves, so a lone cancelled request still stops its query.
type summaryFlights struct {
	mu      sync.Mutex
	entries map[string]*summaryFlight
}

type summaryFlight struct {
	done     chan struct{}
	overview Overview
	err      error
	waiters  int
	cancel   context.CancelFunc
	expires  time.Time
}

type overviewCompute func(context.Context, Query) (Overview, error)

func (f *summaryFlights) doOverview(ctx context.Context, ttl time.Duration, clock func() time.Time, q Query, compute overviewCompute) (Overview, error) {
	return f.doOverviewWithFallback(ctx, ttl, clock, q, nil, compute)
}

func (f *summaryFlights) doOverviewWithFallback(ctx context.Context, ttl time.Duration, clock func() time.Time, q Query, fallback *summaryFlights, compute overviewCompute) (Overview, error) {
	now := clock()
	key := summaryKey(q, ttl)
	if items, ok, err := f.fallbackItems(ctx, key, now, fallback); err != nil {
		return Overview{}, err
	} else if ok {
		return Overview{Items: items}, nil
	}
	e := f.join(ctx, key, now, ttl, q, compute)

	select {
	case <-e.done:
		if e.err != nil {
			return Overview{}, e.err
		}
		return cloneOverview(e.overview), nil
	case <-ctx.Done():
		f.leave(key, e)
		return Overview{}, ctx.Err()
	}
}

func (f *summaryFlights) fallbackItems(ctx context.Context, key string, now time.Time, fallback *summaryFlights) ([]SummaryComparison, bool, error) {
	if fallback == nil || f.hasEntry(key, now) {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	items, ok := fallback.lookupCompletedItems(key, now)
	return items, ok, nil
}

func (f *summaryFlights) leave(key string, e *summaryFlight) {
	f.mu.Lock()
	e.waiters--
	select {
	case <-e.done:
	default:
		if e.waiters == 0 {
			e.cancel()
			if f.entries[key] == e {
				delete(f.entries, key)
			}
		}
	}
	f.mu.Unlock()
}

func (f *summaryFlights) hasEntry(key string, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.entries[key]
	if e == nil {
		return false
	}
	if !e.expires.IsZero() && !now.Before(e.expires) {
		delete(f.entries, key)
		return false
	}
	return true
}

func (f *summaryFlights) lookupCompletedItems(key string, now time.Time) ([]SummaryComparison, bool) {
	f.mu.Lock()
	e := f.entries[key]
	if e == nil {
		f.mu.Unlock()
		return nil, false
	}
	if !e.expires.IsZero() && !now.Before(e.expires) {
		delete(f.entries, key)
		f.mu.Unlock()
		return nil, false
	}
	select {
	case <-e.done:
	default:
		f.mu.Unlock()
		return nil, false
	}
	if e.expires.IsZero() || e.err != nil {
		f.mu.Unlock()
		return nil, false
	}
	items := e.overview.Items
	f.mu.Unlock()
	return cloneSummaries(items), true
}

func (f *summaryFlights) join(ctx context.Context, key string, now time.Time, ttl time.Duration, q Query, compute overviewCompute) *summaryFlight {
	f.mu.Lock()
	if f.entries == nil {
		f.entries = map[string]*summaryFlight{}
	}
	e := f.entries[key]
	if e != nil && !e.expires.IsZero() && !now.Before(e.expires) {
		delete(f.entries, key)
		e = nil
	}
	if e == nil {
		cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		e = &summaryFlight{done: make(chan struct{}), cancel: cancel}
		f.entries[key] = e
		f.pruneLocked(key, now)
		go f.run(cctx, key, e, q, now, now.Add(ttl), compute)
	}
	e.waiters++
	f.mu.Unlock()
	return e
}

func (f *summaryFlights) run(ctx context.Context, key string, e *summaryFlight, q Query, now, expires time.Time, compute overviewCompute) {
	overview, err := compute(ctx, q)
	f.mu.Lock()
	e.overview, e.err = overview, err
	if err != nil {
		if f.entries[key] == e {
			delete(f.entries, key)
		}
	} else {
		e.expires = expires
		if f.entries[key] == e {
			f.pruneLocked(key, now)
		}
	}
	f.mu.Unlock()
	e.cancel()
	close(e.done)
}

func cloneOverview(in Overview) Overview {
	return Overview{Items: cloneSummaries(in.Items),
		Current:  FleetMetrics{Ping: cloneFloat(in.Current.Ping), IPChanges: in.Current.IPChanges},
		Previous: FleetMetrics{Ping: cloneFloat(in.Previous.Ping), IPChanges: in.Previous.IPChanges}}
}

const maxSummaryFlights = 64

func (f *summaryFlights) pruneLocked(keep string, now time.Time) {
	if len(f.entries) <= maxSummaryFlights {
		return
	}
	f.deleteExpiredLocked(keep, now)
	for k, e := range f.entries {
		if len(f.entries) <= maxSummaryFlights {
			return
		}
		if k != keep && !e.expires.IsZero() {
			delete(f.entries, k)
		}
	}
}

func (f *summaryFlights) deleteExpiredLocked(keep string, now time.Time) {
	for k, e := range f.entries {
		if k != keep && !e.expires.IsZero() && !now.Before(e.expires) {
			delete(f.entries, k)
		}
	}
}

func summaryKey(q Query, step time.Duration) string {
	return fmt.Sprintf("%q|%q|%t|%q|%t|%q|%d|%d|%d|%d", q.Engine, q.ISP,
		q.NodesSet, canonicalIDs(q.NodeIDs), q.ISPsSet, canonicalIDs(q.ISPIDs),
		q.To.Truncate(step).UnixNano(), int64(q.To.Sub(q.From)), int64(q.From.Sub(q.PreviousTo)), int64(q.PreviousTo.Sub(q.PreviousFrom)))
}

// CanonicalRelativeWindow gives all callers in one TTL step the same bounds.
// Moving every boundary together preserves the requested period lengths and
// keeps cached summaries no more than one step behind the requested end.
// Explicit windows retain their exact bounds.
func CanonicalRelativeWindow(q Query, step time.Duration) Query {
	if !q.Relative || step <= 0 {
		return q
	}
	shift := q.To.Truncate(step).Sub(q.To)
	q.From = q.From.Add(shift)
	q.To = q.To.Add(shift)
	q.PreviousFrom = q.PreviousFrom.Add(shift)
	q.PreviousTo = q.PreviousTo.Add(shift)
	return q
}

func canonicalIDs(ids []string) string {
	ordered := slices.Clone(ids)
	slices.Sort(ordered)
	return strings.Join(ordered, ",")
}

// cloneSummaries gives each caller its own non-nil slice, matching Summary's
// make(..., 0) result for empty fleets. Every pointer and the percentiles slice
// is copied too, so a caller mutating its result cannot change the cached one.
func cloneSummaries(items []SummaryComparison) []SummaryComparison {
	out := make([]SummaryComparison, len(items))
	copy(out, items)
	for i := range out {
		out[i].Current = out[i].Current.clone()
		out[i].Previous = out[i].Previous.clone()
	}
	return out
}

func (n NodeSummary) clone() NodeSummary {
	n.SuccessRate = cloneFloat(n.SuccessRate)
	n.DownPct = cloneFloat(n.DownPct)
	n.UpPct = cloneFloat(n.UpPct)
	n.Stability = cloneFloat(n.Stability)
	n.Down = n.Down.clone()
	n.Up = n.Up.clone()
	n.Ping = n.Ping.clone()
	n.Jitter = n.Jitter.clone()
	n.Loss = n.Loss.clone()
	return n
}

func (m MetricSummary) clone() MetricSummary {
	m.Mean = cloneFloat(m.Mean)
	m.Median = cloneFloat(m.Median)
	m.Min = cloneFloat(m.Min)
	m.Max = cloneFloat(m.Max)
	m.P5 = cloneFloat(m.P5)
	m.P50 = cloneFloat(m.P50)
	m.P95 = cloneFloat(m.P95)
	m.P99 = cloneFloat(m.P99)
	m.Std = cloneFloat(m.Std)
	m.percentiles = slices.Clone(m.percentiles) // keeps nil vs empty
	return m
}

// cloneFloat copies one value; nil stays nil and costs no allocation.
func cloneFloat(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
