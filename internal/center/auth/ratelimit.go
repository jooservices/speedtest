package auth

import (
	"sort"
	"strings"
	"sync"
	"time"
)

const maxRateLimitKeys = 10000

type rateBucket struct {
	attempts []time.Time
}

// RateLimiter tracks a bounded sliding window independently by peer IP and
// normalized account email. It is safe for concurrent handler use.
type RateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	buckets map[string]rateBucket
	checks  uint64
}

func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	return &RateLimiter{limit: limit, window: window, buckets: make(map[string]rateBucket)}
}

// Allow records a login attempt when both the IP and the account are under
// the limit and both of its keys can be recorded. retryAfter is the longer
// wait either bucket requires or, when the key cap leaves no room for both
// keys without ending a lockout, the wait until enough lockouts lapse. A
// refused attempt changes no counter and adds no key.
func (l *RateLimiter) Allow(ip, email string, now time.Time) (allowed bool, retryAfter time.Duration) {
	if l == nil || l.limit < 1 || l.window <= 0 {
		return true, 0
	}
	keys := attemptKeys(ip, email)
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.checks++
	if l.checks%64 == 0 {
		l.prune(cutoff)
	}
	if wait := l.waitFor(keys, cutoff, now); wait > 0 {
		return false, wait
	}
	if wait := l.reserve(keys, cutoff, now); wait > 0 {
		return false, wait
	}
	l.record(keys, cutoff, now)
	return true, 0
}

func attemptKeys(ip, email string) []string {
	account := strings.ToLower(strings.TrimSpace(email))
	return []string{"ip:" + ip, "account:" + account}
}

func (l *RateLimiter) waitFor(keys []string, cutoff, now time.Time) time.Duration {
	var wait time.Duration
	for _, key := range keys {
		bucket := l.withinWindow(l.buckets[key], cutoff)
		if len(bucket.attempts) < l.limit {
			continue
		}
		if candidate := bucket.attempts[0].Add(l.window).Sub(now); candidate > wait {
			wait = candidate
		}
	}
	return wait
}

func (l *RateLimiter) record(keys []string, cutoff, now time.Time) {
	for _, key := range keys {
		bucket := l.withinWindow(l.buckets[key], cutoff)
		bucket.attempts = append(bucket.attempts, now)
		l.buckets[key] = bucket
	}
}

// reserve makes room for every key the limiter does not hold yet, so an
// admitted attempt always records both counters. On the normal admission
// path it deletes nothing unless all missing keys then fit, never drops a
// current key or a refusing bucket, and otherwise returns the wait until
// enough lockouts lapse to make room. Only when the map is artificially over
// the cap does the scheduled cleanup in evictOldest delete buckets before a
// refusal is decided.
func (l *RateLimiter) reserve(keys []string, cutoff, now time.Time) time.Duration {
	if len(l.buckets) > maxRateLimitKeys {
		l.evictOldest(keys, cutoff)
	}
	need := l.shortfall(keys)
	if need == 0 {
		return 0
	}
	if need > len(keys) {
		// Still over the cap after evictOldest: every other bucket is a
		// lockout, and every attempt held now lapses within one window.
		return l.window
	}
	victims, wait := l.evictionPlan(keys, need, cutoff, now)
	if wait > 0 {
		return wait
	}
	for _, victim := range victims {
		delete(l.buckets, victim.key)
	}
	return 0
}

// shortfall reports how many buckets must go before the missing keys fit.
func (l *RateLimiter) shortfall(keys []string) int {
	missing := 0
	for _, key := range keys {
		if _, ok := l.buckets[key]; !ok {
			missing++
		}
	}
	if missing == 0 {
		return 0
	}
	short := len(l.buckets) + missing - maxRateLimitKeys
	if short < 0 {
		return 0
	}
	return short
}

// evictionPlan picks the n best buckets to drop, n being at most the two
// attempt keys. When fewer than n qualify it picks none and returns how long
// until the remaining slots come from the soonest lockouts to lapse.
func (l *RateLimiter) evictionPlan(keys []string, n int, cutoff, now time.Time) ([]evictCandidate, time.Duration) {
	var spare, locked []evictCandidate
	for key, bucket := range l.buckets {
		if containsKey(keys, key) {
			continue
		}
		live := liveAttempts(bucket, cutoff)
		if !l.refusingLive(live) {
			spare = keepLowest(spare, candidateFor(key, live), n)
			continue
		}
		lapse := live[len(live)-l.limit].Add(l.window)
		locked = keepLowest(locked, evictCandidate{key: key, first: lapse}, n)
	}
	if len(spare) == n {
		return spare, 0
	}
	short := n - len(spare)
	if short > len(locked) {
		return nil, l.window
	}
	return nil, locked[short-1].first.Sub(now)
}

// withinWindow returns bucket trimmed to its live attempts, copying them when
// any were dropped so the stored slice is never shared.
func (l *RateLimiter) withinWindow(bucket rateBucket, cutoff time.Time) rateBucket {
	live := liveAttempts(bucket, cutoff)
	if len(live) == 0 {
		return rateBucket{}
	}
	if len(live) < len(bucket.attempts) {
		bucket.attempts = append([]time.Time(nil), live...)
	}
	return bucket
}

func (l *RateLimiter) prune(cutoff time.Time) {
	for key, bucket := range l.buckets {
		bucket = l.withinWindow(bucket, cutoff)
		if len(bucket.attempts) == 0 {
			delete(l.buckets, key)
			continue
		}
		l.buckets[key] = bucket
	}
	l.evictOldest(nil, cutoff)
}

// evictOldest restores the cap after scheduled or seeded growth, dropping
// empty buckets first, then those furthest from the limit, then the oldest,
// with the key breaking ties. It sorts once, so a large overflow costs
// n log n rather than a rescan per deletion. Keys in keep and refusing
// buckets stay; when too few qualify the map stays over the cap until
// those lockouts lapse.
func (l *RateLimiter) evictOldest(keep []string, cutoff time.Time) {
	excess := len(l.buckets) - maxRateLimitKeys
	if excess <= 0 {
		return
	}
	candidates := make([]evictCandidate, 0, len(l.buckets))
	for key, bucket := range l.buckets {
		live := liveAttempts(bucket, cutoff)
		if containsKey(keep, key) || l.refusingLive(live) {
			continue
		}
		candidates = append(candidates, candidateFor(key, live))
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].before(candidates[j]) })
	if len(candidates) > excess {
		candidates = candidates[:excess]
	}
	for _, candidate := range candidates {
		delete(l.buckets, candidate.key)
	}
}

// evictCandidate orders buckets for eviction: fewest live attempts, then
// oldest first attempt, then key, so the choice never depends on map order.
type evictCandidate struct {
	key   string
	count int
	first time.Time
}

func candidateFor(key string, live []time.Time) evictCandidate {
	candidate := evictCandidate{key: key, count: len(live)}
	if len(live) > 0 {
		candidate.first = live[0]
	}
	return candidate
}

func (c evictCandidate) before(other evictCandidate) bool {
	if c.count != other.count {
		return c.count < other.count
	}
	if !c.first.Equal(other.first) {
		return c.first.Before(other.first)
	}
	return c.key < other.key
}

// keepLowest inserts candidate into list, which stays sorted and holds at
// most n entries. n is at most two on the admission path.
func keepLowest(list []evictCandidate, candidate evictCandidate, n int) []evictCandidate {
	at := len(list)
	for at > 0 && candidate.before(list[at-1]) {
		at--
	}
	if at >= n {
		return list
	}
	if len(list) < n {
		list = append(list, evictCandidate{})
	}
	copy(list[at+1:], list[at:])
	list[at] = candidate
	return list
}

// liveAttempts returns the attempts after cutoff without copying them.
func liveAttempts(bucket rateBucket, cutoff time.Time) []time.Time {
	first := 0
	for first < len(bucket.attempts) && !bucket.attempts[first].After(cutoff) {
		first++
	}
	return bucket.attempts[first:]
}

func containsKey(keys []string, key string) bool {
	for _, candidate := range keys {
		if candidate == key {
			return true
		}
	}
	return false
}

func (l *RateLimiter) refusingLive(live []time.Time) bool {
	return l.limit > 0 && len(live) >= l.limit
}
