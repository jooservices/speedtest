package dashboard

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jooservices/speedtest/internal/center/stats"
)

// Source builds a dashboard snapshot.
type Source interface {
	Snapshot(ctx context.Context, q stats.Query) (Snapshot, error)
	Series(ctx context.Context, q stats.Query, percent bool, maxPoints int) ([]stats.Series, error)
}

// Cached shares one snapshot between concurrent and repeated requests. The
// snapshot aggregates the whole fleet over a window, which is the most
// expensive read; owners polling several tabs should not multiply that cost.
// Requests inside one TTL step for the same window share one computation, so a
// snapshot is at most TTL old. Failed computations are never cached.
type Cached struct {
	Source Source
	TTL    time.Duration
	Now    func() time.Time

	mu      sync.Mutex
	entries map[string]*entry
}

type entry struct {
	done    chan struct{}
	snap    Snapshot
	err     error
	expires time.Time
}

// Series is not cached; it passes straight through.
func (c *Cached) Series(ctx context.Context, q stats.Query, percent bool, maxPoints int) ([]stats.Series, error) {
	return c.Source.Series(ctx, q, percent, maxPoints)
}

const maxCachedSnapshots = 64

// Snapshot returns a snapshot at most TTL old.
func (c *Cached) Snapshot(ctx context.Context, q stats.Query) (Snapshot, error) {
	if c.TTL <= 0 {
		return c.Source.Snapshot(ctx, q)
	}
	q = stats.CanonicalRelativeWindow(q, c.TTL)
	now := c.now()
	key := c.key(q)
	e := c.lookupOrStart(ctx, key, q, now)
	select {
	case <-e.done:
		return e.snap, e.err
	case <-ctx.Done():
		return Snapshot{}, ctx.Err()
	}
}

func (c *Cached) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Cached) lookupOrStart(ctx context.Context, key string, q stats.Query, now time.Time) *entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*entry{}
	}
	if e := c.entries[key]; e != nil && (e.expires.IsZero() || !now.After(e.expires)) {
		return e
	}
	e := &entry{done: make(chan struct{})}
	c.entries[key] = e
	c.pruneLocked(key, now)
	// The computation is detached from the first caller so its cancellation does not fail the others.
	go c.run(ctx, key, e, q, now, now.Add(c.TTL))
	return e
}

func (c *Cached) run(ctx context.Context, key string, e *entry, q stats.Query, now, expires time.Time) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	e.snap, e.err = c.Source.Snapshot(cctx, q)
	c.finish(key, e, now, expires)
}

func (c *Cached) finish(key string, e *entry, now, expires time.Time) {
	c.mu.Lock()
	if e.err != nil {
		if c.entries[key] == e {
			delete(c.entries, key)
		}
	} else {
		e.expires = expires
		if c.entries[key] == e {
			c.pruneLocked(key, now)
		}
	}
	c.mu.Unlock()
	close(e.done)
}

func (c *Cached) pruneLocked(keep string, now time.Time) {
	if len(c.entries) <= maxCachedSnapshots {
		return
	}
	c.deleteExpiredLocked(keep, now)
	// Exact explicit bounds can create many keys within one TTL. Keep
	// in-flight work and the just-published/new key, bounding completed entries.
	for k, v := range c.entries {
		if len(c.entries) <= maxCachedSnapshots {
			return
		}
		if k != keep && !v.expires.IsZero() {
			delete(c.entries, k)
		}
	}
}

func (c *Cached) deleteExpiredLocked(keep string, now time.Time) {
	for k, v := range c.entries {
		if k != keep && !v.expires.IsZero() && now.After(v.expires) {
			delete(c.entries, k)
		}
	}
}

func (c *Cached) key(q stats.Query) string {
	// Relative bounds were already canonicalized. Explicit bounds must stay exact:
	// two user-selected windows inside one TTL step can contain different rows.
	return fmt.Sprintf("%s|%v|%s|%v|%v|%s|%s|%s|%s|%s|%s|%s|%s", strings.Join(q.NodeIDs, ","), q.NodesSet,
		strings.Join(q.ISPIDs, ","), q.ISPsSet, q.Relative,
		formatExactTime(q.From), formatExactTime(q.To), formatExactTime(q.PreviousFrom), formatExactTime(q.PreviousTo),
		q.Timezone, q.Bucket, q.Engine, q.ISP)
}

func formatExactTime(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}
