package stats

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// statisticsLatency keeps the complete store-call cost, including row decoding.
// Query errors stop measurement immediately; they are never retried.
func statisticsLatency(run func() error, now func() time.Time) (time.Duration, time.Duration, []time.Duration, error) {
	const attempts = latencyAttempts
	samples := make([]time.Duration, 0, attempts)
	for range attempts {
		started := now()
		if err := run(); err != nil {
			return 0, 0, samples, err
		}
		elapsed := now().Sub(started)
		samples = append(samples, elapsed)
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	return sorted[len(sorted)/2], sorted[len(sorted)-1], samples, nil
}

// The budget the product documents is the typical latency of a statistics query: a median under 300 ms on a
// one-year dataset. The slowest of the five samples is a different measurement and needs its own limit. It
// used to be called p95 and held to the median's budget, which made one scheduling hiccup on a shared
// machine fail the whole gate; it is a maximum, not a percentile, and the product's own percentiles are
// interpolated anyway (summarizeValues gives p95 48 for 10, 20, 30, 40, 50, not 50). Measured on 2026-12-15
// (JOOST-200): healthy runs had medians of 190 to 240 ms with a slowest sample of 373 ms, so the slowest is
// allowed twice the median's budget, which still catches a query that is slow in every run.
const (
	medianLatencyBudget  = 300 * time.Millisecond
	slowestLatencyBudget = 600 * time.Millisecond
)

// latencyBudgetFailure returns the message for a sample set that misses its budget, or an empty string when
// it holds. It takes the measured numbers rather than running the query, so the rule itself can be tested.
func latencyBudgetFailure(name string, median, slowest time.Duration) string {
	switch {
	case median >= medianLatencyBudget:
		return fmt.Sprintf("%s median=%s must stay under %s: the typical query is too slow", name, median, medianLatencyBudget)
	case slowest >= slowestLatencyBudget:
		return fmt.Sprintf("%s slowest of 5 runs=%s must stay under %s; the median %s is within %s",
			name, slowest, slowestLatencyBudget, median, medianLatencyBudget)
	default:
		return ""
	}
}

func TestStatisticsLatency(t *testing.T) {
	tests := []struct {
		durations []time.Duration
		p50, p95  time.Duration
	}{
		{[]time.Duration{900 * time.Millisecond, 400 * time.Millisecond, 200 * time.Millisecond, 600 * time.Millisecond, 700 * time.Millisecond}, 600 * time.Millisecond, 900 * time.Millisecond},
		{[]time.Duration{300 * time.Millisecond, 400 * time.Millisecond, 500 * time.Millisecond, 600 * time.Millisecond, 700 * time.Millisecond}, 500 * time.Millisecond, 700 * time.Millisecond},
	}
	for _, tc := range tests {
		clock := time.Unix(0, 0)
		calls := 0
		p50, p95, samples, err := statisticsLatency(func() error {
			clock = clock.Add(tc.durations[calls])
			calls++
			return nil
		}, func() time.Time { return clock })
		if err != nil || calls != 5 || p50 != tc.p50 || p95 != tc.p95 || !slices.Equal(samples, tc.durations) {
			t.Fatalf("p50=%v p95=%v samples=%v calls=%d err=%v; want p50=%v p95=%v samples=%v calls=5", p50, p95, samples, calls, err, tc.p50, tc.p95, tc.durations)
		}
	}
}

func TestStatisticsLatencyStopsOnQueryError(t *testing.T) {
	want := errors.New("query failed")
	calls := 0
	p50, p95, samples, err := statisticsLatency(func() error {
		calls++
		return want
	}, time.Now)
	if !errors.Is(err, want) || calls != 1 || p50 != 0 || p95 != 0 || len(samples) != 0 {
		t.Fatalf("p50=%v p95=%v samples=%v calls=%d err=%v; want original error after one call", p50, p95, samples, calls, err)
	}
}

// One function per acceptance criterion: the matrix reads the identifier from the name, and four criteria in
// one function pushed its cyclomatic complexity to 14, over the project's limit of 10.

func TestLatencyBudgetAC1MedianIsTheGate(t *testing.T) {
	const ms = time.Millisecond
	if latencyBudgetFailure("events", 300*ms, 300*ms) == "" {
		t.Fatal("a median at the budget must fail")
	}
	if latencyBudgetFailure("events", 299*ms, 599*ms) != "" {
		t.Fatal("a median inside the budget must pass")
	}
}

func TestLatencyBudgetAC2OneSlowSampleDoesNotFailTheStage(t *testing.T) {
	const ms = time.Millisecond
	// The real run of 2026-12-15: samples 230, 189, 237, 242 and 373 ms.
	if failure := latencyBudgetFailure("events (600 linked alerts)", 237*ms, 373*ms); failure != "" {
		t.Fatalf("one slow run is not a regression: %q", failure)
	}
}

func TestLatencyBudgetAC3SlowInEveryRunStillFails(t *testing.T) {
	const ms = time.Millisecond
	failure := latencyBudgetFailure("events (600 linked alerts)", 450*ms, 500*ms)
	if failure == "" || !strings.Contains(failure, "events (600 linked alerts)") {
		t.Fatalf("a slow query must fail and name itself: %q", failure)
	}
}

func TestLatencyBudgetAC4MessageNamesTheMeasurementAndItsLimit(t *testing.T) {
	const ms = time.Millisecond
	slowMedian := latencyBudgetFailure("events", 400*ms, 410*ms)
	if !strings.Contains(slowMedian, "median") || !strings.Contains(slowMedian, "300ms") {
		t.Fatalf("a slow median must name the median and its limit: %q", slowMedian)
	}
	slowTail := latencyBudgetFailure("events", 200*ms, 700*ms)
	if !strings.Contains(slowTail, "slowest of 5") || !strings.Contains(slowTail, "600ms") {
		t.Fatalf("a slow tail must name the slowest run and its limit: %q", slowTail)
	}
}

func TestLatencyBudgetFailure(t *testing.T) {
	const ms = time.Millisecond
	tests := []struct {
		name            string
		median, slowest time.Duration
		wantFailure     bool
		why             string
	}{
		// The run that failed the gate on 2026-12-15 and should not have: samples 230, 189, 237, 242, 373 ms.
		// Under the old rule, which held the slowest of five to the median's 300 ms budget, this failed.
		{"events (600 linked alerts)", 237 * ms, 373 * ms, false, "one slow run among healthy ones is not a regression"},
		{"events (600 linked alerts)", 299 * ms, 599 * ms, false, "both measurements just inside their budgets"},
		{"events (600 linked alerts)", 300 * ms, 300 * ms, true, "the median reached its budget"},
		{"events (600 linked alerts)", 450 * ms, 500 * ms, true, "every run is slow, which the median shows"},
		{"events (600 linked alerts)", 200 * ms, 600 * ms, true, "the slowest run reached its own budget"},
		{"events (600 linked alerts)", 200 * ms, 1500 * ms, true, "a run far outside any tolerance"},
	}
	for _, tc := range tests {
		failure := latencyBudgetFailure(tc.name, tc.median, tc.slowest)
		if (failure != "") != tc.wantFailure {
			t.Fatalf("median=%s slowest=%s gave %q; want failure=%v because %s", tc.median, tc.slowest, failure, tc.wantFailure, tc.why)
		}
		if tc.wantFailure && !strings.Contains(failure, tc.name) {
			t.Fatalf("the failure message must name the query: %q", failure)
		}
	}
}

func TestLatencyBudgetFailureNamesWhichMeasurementMissed(t *testing.T) {
	const ms = time.Millisecond
	slowMedian := latencyBudgetFailure("events", 400*ms, 410*ms)
	if !strings.Contains(slowMedian, "median") || strings.Contains(slowMedian, "slowest of 5") {
		t.Fatalf("a slow median must be reported as the median: %q", slowMedian)
	}
	slowTail := latencyBudgetFailure("events", 200*ms, 700*ms)
	if !strings.Contains(slowTail, "slowest of 5") || !strings.Contains(slowTail, "median 200ms") {
		t.Fatalf("a slow tail must be reported as the slowest run and say the median was fine: %q", slowTail)
	}
	// One slow sample among healthy ones is exactly this branch, so the message must not claim the opposite.
	for _, wrong := range []string{"every run is slow", "percentile", "p95"} {
		if strings.Contains(slowTail, wrong) {
			t.Fatalf("the slowest-run message must not say %q: %q", wrong, slowTail)
		}
	}
}
