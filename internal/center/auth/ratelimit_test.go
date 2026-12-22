package auth

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestRateLimiterLimitsByIPAndAccountAndExpiresAttempts(t *testing.T) {
	start := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(2, time.Minute)
	for _, attempt := range [][2]string{{"192.0.2.1", "Owner@example.com"}, {"192.0.2.1", "other@example.com"}} {
		if allowed, _ := limiter.Allow(attempt[0], attempt[1], start); !allowed {
			t.Fatal("a request below both limits was rejected")
		}
	}
	if allowed, wait := limiter.Allow("192.0.2.1", "third@example.com", start.Add(time.Second)); allowed || wait != 59*time.Second {
		t.Fatalf("same-IP request = %v, %s; want blocked for 59s", allowed, wait)
	}
	if allowed, _ := limiter.Allow("192.0.2.2", "OWNER@example.com", start.Add(time.Second)); !allowed {
		t.Fatal("a request from a new IP below the account limit was rejected")
	}
	if allowed, _ := limiter.Allow("192.0.2.3", "owner@example.com", start.Add(2*time.Second)); allowed {
		t.Fatal("case-insensitive account limit did not apply")
	}
	if allowed, _ := limiter.Allow("192.0.2.2", "owner@example.com", start.Add(62*time.Second)); !allowed {
		t.Fatal("expired attempts continued to block the request")
	}
}

func TestRateLimiterAllowsConcurrentCallsSafely(t *testing.T) {
	limiter := NewRateLimiter(1000, time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if allowed, _ := limiter.Allow("192.0.2.1", "owner@example.com", time.Now()); !allowed {
				t.Error("concurrent request unexpectedly exceeded the limit")
			}
		}()
	}
	wg.Wait()
}

func TestRateLimiterDisabled(t *testing.T) {
	if allowed, wait := NewRateLimiter(0, time.Minute).Allow("", "", time.Now()); !allowed || wait != 0 {
		t.Fatal("zero-limit limiter must fail open for an explicitly disabled configuration")
	}
	var limiter *RateLimiter
	if allowed, _ := limiter.Allow("", "", time.Now()); !allowed {
		t.Fatal("nil limiter must allow")
	}
}

func TestRateLimiterBoundsKeysAndPrunesExpiredAttempts(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(1, time.Minute)
	for index := 0; index < maxRateLimitKeys; index++ {
		limiter.buckets[fmt.Sprintf("ip:%d", index)] = rateBucket{attempts: []time.Time{now}}
	}
	if allowed, wait := limiter.Allow("new-ip", "new@example.com", now); allowed || wait != time.Minute {
		t.Fatalf("all-locked map allowed=%v wait=%s, want refused for 1m until a lockout lapses", allowed, wait)
	}
	if len(limiter.buckets) != maxRateLimitKeys {
		t.Fatalf("refusal left %d keys, want %d unchanged", len(limiter.buckets), maxRateLimitKeys)
	}

	limiter.buckets["expired"] = rateBucket{attempts: []time.Time{now.Add(-2 * time.Minute)}}
	limiter.prune(now.Add(-time.Minute))
	if _, exists := limiter.buckets["expired"]; exists {
		t.Fatal("prune retained a bucket whose attempts expired")
	}
	// Buckets below the limit are the ones eviction may drop to restore the cap.
	limiter.limit = 2
	for index := 0; index <= maxRateLimitKeys; index++ {
		limiter.buckets[fmt.Sprintf("retained:%d", index)] = rateBucket{attempts: []time.Time{now}}
	}
	limiter.prune(now.Add(-time.Minute))
	if len(limiter.buckets) > maxRateLimitKeys {
		t.Fatalf("prune retained %d keys above the configured maximum", len(limiter.buckets))
	}

	limiter.buckets = make(map[string]rateBucket, maxRateLimitKeys+1)
	for index := 0; index <= maxRateLimitKeys; index++ {
		limiter.buckets[fmt.Sprintf("empty:%d", index)] = rateBucket{}
	}
	limiter.evictOldest(nil, now.Add(-time.Minute))
	if len(limiter.buckets) != maxRateLimitKeys {
		t.Fatalf("evictOldest left %d empty buckets, want %d", len(limiter.buckets), maxRateLimitKeys)
	}
}

func TestRateLimiterTrimsPartialWindowBucket(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(3, time.Minute)
	bucket := rateBucket{attempts: []time.Time{now.Add(-2 * time.Minute), now.Add(-30 * time.Second)}}
	trimmed := limiter.withinWindow(bucket, now.Add(-time.Minute))
	if len(trimmed.attempts) != 1 || !trimmed.attempts[0].Equal(now.Add(-30*time.Second)) {
		t.Fatalf("withinWindow() = %v, want only the recent attempt", trimmed.attempts)
	}
}

func TestAC1LockedAccountStaysLockedWhenTheMapIsFull(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(2, time.Minute)
	const locked = "account:locked@example.com"
	lockedAt := now.Add(-50 * time.Second)
	limiter.buckets[locked] = rateBucket{attempts: []time.Time{lockedAt, lockedAt.Add(time.Second)}}
	for len(limiter.buckets) < maxRateLimitKeys {
		limiter.buckets[fmt.Sprintf("ip:pad-%d", len(limiter.buckets))] = rateBucket{attempts: []time.Time{now.Add(-time.Second)}}
	}
	if allowed, wait := limiter.Allow("198.51.100.8", "fresh@example.com", now); !allowed {
		t.Fatalf("new address was refused for %s", wait)
	}
	if _, ok := limiter.buckets[locked]; !ok {
		t.Fatal("full-map attempt removed the locked account")
	}
	allowed, wait := limiter.Allow("198.51.100.9", "locked@example.com", now)
	if allowed || wait != 10*time.Second {
		t.Fatalf("locked account allowed=%v wait=%s, want refused for 10s", allowed, wait)
	}
}

func TestAC2RefusedAttemptDoesNotAddAKey(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(1, time.Minute)
	if allowed, _ := limiter.Allow("192.0.2.10", "known@example.com", now); !allowed {
		t.Fatal("first attempt should pass")
	}
	before := len(limiter.buckets)
	allowed, wait := limiter.Allow("192.0.2.10", "Unseen@Example.com", now.Add(time.Second))
	if allowed || wait != 59*time.Second {
		t.Fatalf("refused attempt allowed=%v wait=%s, want refused for 59s", allowed, wait)
	}
	if _, ok := limiter.buckets["account:unseen@example.com"]; ok {
		t.Fatal("refused attempt inserted an account key")
	}
	if len(limiter.buckets) != before {
		t.Fatalf("keys before %d after %d", before, len(limiter.buckets))
	}
}

func TestAC3FullRefusingMapRemovesNoneAndAnswers(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(1, time.Minute)
	for index := 0; index < maxRateLimitKeys; index++ {
		limiter.buckets[fmt.Sprintf("account:%d@example.com", index)] = rateBucket{attempts: []time.Time{now.Add(-time.Second)}}
	}
	before := copyBucketKeys(limiter)
	allowed, wait := limiter.Allow("198.51.100.50", "extra@example.com", now)
	if allowed || wait != 59*time.Second {
		t.Fatalf("answer allowed=%v wait=%s, want refused for 59s until a lockout lapses", allowed, wait)
	}
	if missing := missingBucketKey(before, limiter); missing != "" {
		t.Fatalf("evicted refusing bucket %s", missing)
	}
	if len(limiter.buckets) != maxRateLimitKeys {
		t.Fatalf("refusal changed the map to %d keys, want %d", len(limiter.buckets), maxRateLimitKeys)
	}
	allowed, wait = limiter.Allow("198.51.100.51", "0@example.com", now)
	if allowed || wait != 59*time.Second {
		t.Fatalf("locked account allowed=%v wait=%s, want refused for 59s", allowed, wait)
	}
}

func TestAC4PruneRemovesBucketsPastTheWindow(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(5, 15*time.Minute)
	limiter.buckets["account:old@example.com"] = rateBucket{attempts: []time.Time{now.Add(-16 * time.Minute)}}
	limiter.buckets["ip:192.0.2.20"] = rateBucket{attempts: []time.Time{now.Add(-20 * time.Minute), now.Add(-16 * time.Minute)}}
	limiter.buckets["account:fresh@example.com"] = rateBucket{attempts: []time.Time{now.Add(-time.Minute)}}
	limiter.prune(now.Add(-15 * time.Minute))
	if _, ok := limiter.buckets["account:old@example.com"]; ok {
		t.Fatal("prune kept an account bucket past the window")
	}
	if _, ok := limiter.buckets["ip:192.0.2.20"]; ok {
		t.Fatal("prune kept an address bucket past the window")
	}
	if _, ok := limiter.buckets["account:fresh@example.com"]; !ok {
		t.Fatal("prune removed a bucket still inside the window")
	}
}

// TestRefusedAddressCannotFillTenThousandKeys settles the open question in
// JOOST-201: one address that is already refusing cannot occupy the key cap
// by varying the account on each refused attempt.
func TestRefusedAddressCannotFillTenThousandKeys(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	limiter := NewRateLimiter(1, time.Minute)
	if allowed, _ := limiter.Allow("192.0.2.8", "seed@example.com", now); !allowed {
		t.Fatal("seed attempt was refused")
	}
	high, present := sprayRefusedAccounts(t, limiter, now)
	t.Logf("high-water mark %d, sprayed keys still present %d, cap %d", high, present, maxRateLimitKeys)
	if high != 2 {
		t.Fatalf("high-water mark = %d, want 2 (seed keys only)", high)
	}
	if present != 0 {
		t.Fatalf("%d refused keys still present, want 0", present)
	}
}

func sprayRefusedAccounts(t *testing.T, limiter *RateLimiter, now time.Time) (int, int) {
	t.Helper()
	high := len(limiter.buckets)
	for i := 0; i < maxRateLimitKeys; i++ {
		email := fmt.Sprintf("spray%d@example.com", i)
		allowed, _ := limiter.Allow("192.0.2.8", email, now)
		if allowed {
			t.Fatal("refusing address accepted another attempt")
		}
		if len(limiter.buckets) > high {
			high = len(limiter.buckets)
		}
	}
	present := 0
	for i := 0; i < maxRateLimitKeys; i++ {
		if _, ok := limiter.buckets[fmt.Sprintf("account:spray%d@example.com", i)]; ok {
			present++
		}
	}
	return high, present
}

func copyBucketKeys(limiter *RateLimiter) map[string]struct{} {
	keys := make(map[string]struct{}, len(limiter.buckets))
	for key := range limiter.buckets {
		keys[key] = struct{}{}
	}
	return keys
}

func missingBucketKey(before map[string]struct{}, limiter *RateLimiter) string {
	for key := range before {
		if _, ok := limiter.buckets[key]; !ok {
			return key
		}
	}
	return ""
}

// TestRateLimiterReservesBothKeysOrRefusesWithoutChanges covers partial
// capacity and each held side: an attempt is admitted only when both keys fit,
// a refusal deletes and adds nothing, and the retry at the exact wait passes.
func TestRateLimiterReservesBothKeysOrRefusesWithoutChanges(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	expired := rateBucket{attempts: []time.Time{now.Add(-2 * time.Minute)}}
	cases := []struct {
		name string
		held map[string]rateBucket
		size int
		want time.Duration
	}{
		{"one free slot for two new keys", nil, maxRateLimitKeys - 1, 10 * time.Second},
		{"full map for two new keys", nil, maxRateLimitKeys, 20 * time.Second},
		{"one evictable bucket for two new keys", map[string]rateBucket{"spare": {}}, maxRateLimitKeys, 10 * time.Second},
		{"address held and account new", map[string]rateBucket{"ip:addr-a": expired}, maxRateLimitKeys, 10 * time.Second},
		{"account held and address new", map[string]rateBucket{"account:acct-a": expired}, maxRateLimitKeys, 10 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limiter := NewRateLimiter(1, time.Minute)
			for key, bucket := range tc.held {
				limiter.buckets[key] = bucket
			}
			seedLocked(limiter, tc.size, now)
			before := copyBucketKeys(limiter)
			allowed, wait := limiter.Allow("addr-a", "acct-a", now)
			if allowed || wait != tc.want {
				t.Fatalf("allowed=%v wait=%s, want refused for %s", allowed, wait, tc.want)
			}
			if missing := missingBucketKey(before, limiter); missing != "" || len(limiter.buckets) != len(before) {
				t.Fatalf("refusal changed keys: missing %q, %d keys, want %d", missing, len(limiter.buckets), len(before))
			}
			assertAdmitsBoth(t, limiter, now.Add(tc.want))
		})
	}
}

func TestRateLimiterEvictsFewestThenOldestThenKey(t *testing.T) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-time.Minute)
	limiter := NewRateLimiter(3, time.Minute)
	for index := 0; index < maxRateLimitKeys-1; index++ {
		limiter.buckets[fmt.Sprintf("seed:%d", index)] = rateBucket{attempts: []time.Time{now.Add(-50 * time.Second), now}}
	}
	limiter.buckets["older"] = rateBucket{attempts: []time.Time{now.Add(-40 * time.Second)}}
	limiter.buckets["tie-b"] = rateBucket{attempts: []time.Time{now.Add(-20 * time.Second)}}
	limiter.buckets["tie-a"] = rateBucket{attempts: []time.Time{now.Add(-20 * time.Second)}}
	picked, wait := limiter.evictionPlan(nil, 2, cutoff, now)
	if wait != 0 || len(picked) != 2 || picked[0].key != "older" || picked[1].key != "tie-a" {
		t.Fatalf("bounded selection picked %v wait %s, want older then tie-a", picked, wait)
	}
	limiter.evictOldest(nil, cutoff)
	_, olderKept := limiter.buckets["older"]
	_, tieAKept := limiter.buckets["tie-a"]
	_, tieBKept := limiter.buckets["tie-b"]
	if olderKept || tieAKept || !tieBKept || len(limiter.buckets) != maxRateLimitKeys {
		t.Fatalf("sorted overflow kept older=%v tie-a=%v tie-b=%v with %d keys", olderKept, tieAKept, tieBKept, len(limiter.buckets))
	}
}

func assertAdmitsBoth(t *testing.T, limiter *RateLimiter, at time.Time) {
	t.Helper()
	if allowed, wait := limiter.Allow("addr-a", "acct-a", at); !allowed {
		t.Fatalf("retry at the reported wait was refused for %s", wait)
	}
	for _, key := range []string{"ip:addr-a", "account:acct-a"} {
		if _, ok := limiter.buckets[key]; !ok {
			t.Fatalf("admitted attempt did not record %s", key)
		}
	}
	if len(limiter.buckets) > maxRateLimitKeys {
		t.Fatalf("map holds %d keys, cap is %d", len(limiter.buckets), maxRateLimitKeys)
	}
}

// seedLocked fills the map to size with refusing buckets for a limit of one
// and a one-minute window: two lapse 10s and 20s after now, the rest at 30s.
func seedLocked(limiter *RateLimiter, size int, now time.Time) {
	limiter.buckets["lock:early-a"] = rateBucket{attempts: []time.Time{now.Add(-50 * time.Second)}}
	limiter.buckets["lock:early-b"] = rateBucket{attempts: []time.Time{now.Add(-40 * time.Second)}}
	seedBuckets(limiter, size, now.Add(-30*time.Second))
}

func seedBuckets(limiter *RateLimiter, size int, at time.Time) {
	for index := 0; len(limiter.buckets) < size; index++ {
		limiter.buckets[fmt.Sprintf("seed:%d", index)] = rateBucket{attempts: []time.Time{at}}
	}
}

func BenchmarkRateLimiter(b *testing.B) {
	now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	b.Run("full-evictable", func(b *testing.B) {
		limiter := NewRateLimiter(2, time.Minute)
		seedBuckets(limiter, maxRateLimitKeys, now.Add(-time.Second))
		labels := make([]string, b.N)
		for i := range labels {
			labels[i] = fmt.Sprintf("bench-%d", i)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if allowed, _ := limiter.Allow(labels[i], labels[i], now); !allowed {
				b.Fatal("evictable map refused a new pair")
			}
		}
	})
	b.Run("all-refusing", func(b *testing.B) {
		limiter := NewRateLimiter(1, time.Minute)
		seedBuckets(limiter, maxRateLimitKeys, now.Add(-time.Second))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if allowed, _ := limiter.Allow("bench-addr", "bench-acct", now); allowed {
				b.Fatal("all-refusing map admitted a new pair")
			}
		}
	})
	b.Run("prune", func(b *testing.B) {
		limiter := NewRateLimiter(1, time.Minute)
		template := make(map[string]rateBucket, maxRateLimitKeys)
		for index := 0; index < maxRateLimitKeys; index++ {
			at := now.Add(-time.Second)
			if index%2 == 0 {
				at = now.Add(-2 * time.Minute)
			}
			template[fmt.Sprintf("bench:%d", index)] = rateBucket{attempts: []time.Time{at}}
		}
		cutoff := now.Add(-time.Minute)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			limiter.buckets = make(map[string]rateBucket, len(template))
			for key, bucket := range template {
				limiter.buckets[key] = bucket
			}
			b.StartTimer()
			limiter.prune(cutoff)
		}
	})
}
