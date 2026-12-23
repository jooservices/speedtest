package stats

import (
	"context"
	"fmt"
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
	done    chan struct{}
	items   []SummaryComparison
	err     error
	waiters int
	cancel  context.CancelFunc
	expires time.Time
}

type summaryCompute func(context.Context, Query) ([]SummaryComparison, error)

func (f *summaryFlights) do(ctx context.Context, ttl time.Duration, clock func() time.Time, q Query, compute summaryCompute) ([]SummaryComparison, error) {
	now := clock()
	key := summaryKey(q, ttl)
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
		go f.run(cctx, key, e, q, now.Add(ttl), compute)
	}
	e.waiters++
	f.mu.Unlock()

	select {
	case <-e.done:
		if e.err != nil {
			return nil, e.err
		}
		return cloneSummaries(e.items), nil
	case <-ctx.Done():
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
		return nil, ctx.Err()
	}
}

func (f *summaryFlights) run(ctx context.Context, key string, e *summaryFlight, q Query, expires time.Time, compute summaryCompute) {
	items, err := compute(ctx, q)
	f.mu.Lock()
	e.items, e.err = items, err
	if err != nil {
		if f.entries[key] == e {
			delete(f.entries, key)
		}
	} else {
		e.expires = expires
	}
	f.mu.Unlock()
	e.cancel()
	close(e.done)
}

func (f *summaryFlights) pruneLocked(keep string, now time.Time) {
	if len(f.entries) <= 64 {
		return
	}
	for k, e := range f.entries {
		if k != keep && !e.expires.IsZero() && !now.Before(e.expires) {
			delete(f.entries, k)
		}
	}
}

func summaryKey(q Query, step time.Duration) string {
	return fmt.Sprintf("%q|%q|%t|%q|%t|%q|%d|%d|%d|%d", q.Engine, q.ISP,
		q.NodesSet, strings.Join(q.NodeIDs, ","), q.ISPsSet, strings.Join(q.ISPIDs, ","),
		q.To.Truncate(step).UnixNano(), int64(q.To.Sub(q.From)), int64(q.From.Sub(q.PreviousTo)), int64(q.PreviousTo.Sub(q.PreviousFrom)))
}

// cloneSummaries gives each caller its own non-nil slice, matching Summary's
// make(..., 0) result for empty fleets.
func cloneSummaries(items []SummaryComparison) []SummaryComparison {
	out := make([]SummaryComparison, len(items))
	copy(out, items)
	return out
}
