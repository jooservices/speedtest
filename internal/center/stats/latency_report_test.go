package stats

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// latencyAttempts is the number of measured store calls per query; statisticsLatency uses it.
const latencyAttempts = 5

// latencyReportGroups are the only groups the CI latency report exports (JOOST-278): the unfiltered and the
// filtered AC1 run of the events query (600 linked alerts) over the one-year dataset.
var latencyReportGroups = [...]string{"AC1 primary engine, all ISPs", "AC1 Ookla, Carrier A"}

var latencyRevisionPattern = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

type latencyGroupReport struct {
	Group    string    `json:"group"`
	Query    string    `json:"query"`
	Revision string    `json:"revision"`
	Attempt  string    `json:"attempt"`
	Results  int       `json:"results"`
	SortedMS []float64 `json:"sorted_ms"`
	MedianMS float64   `json:"median_ms"`
	MaxMS    float64   `json:"max_ms"`
	Pass     bool      `json:"pass"`
}

// latencyRunIdentity returns the revision and run attempt for the report. Outside GitHub Actions with neither
// variable set it reports "local". A set value must be a plain SHA or attempt number; rejected values are
// never echoed.
func latencyRunIdentity(getenv func(string) string) (string, string, error) {
	revision, attempt := getenv("GITHUB_SHA"), getenv("GITHUB_RUN_ATTEMPT")
	if revision == "" && attempt == "" && getenv("GITHUB_ACTIONS") != "true" {
		return "local", "local", nil
	}
	if !latencyRevisionPattern.MatchString(revision) {
		return "", "", errors.New("GITHUB_SHA must be 7 to 40 lowercase hex characters")
	}
	if n, err := strconv.Atoi(attempt); err != nil || n < 1 || strconv.Itoa(n) != attempt {
		return "", "", errors.New("GITHUB_RUN_ATTEMPT must be a positive integer")
	}
	return revision, attempt, nil
}

func latencyReportMilliseconds(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// latencyReportLine renders one bounded PERF_GROUP line: identity, sorted samples, median and maximum. It only
// accepts a known group and a complete sample set, so a failed or partial measurement cannot be reported.
func latencyReportLine(group, query string, samples []time.Duration, results int, getenv func(string) string) (string, error) {
	if !slices.Contains(latencyReportGroups[:], group) {
		return "", errors.New("unknown latency report group")
	}
	if len(samples) != latencyAttempts {
		return "", fmt.Errorf("latency report needs %d samples, got %d", latencyAttempts, len(samples))
	}
	revision, attempt, err := latencyRunIdentity(getenv)
	if err != nil {
		return "", err
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	median, slowest := sorted[len(sorted)/2], sorted[len(sorted)-1]
	report := latencyGroupReport{Group: group, Query: query, Revision: revision, Attempt: attempt, Results: results,
		MedianMS: latencyReportMilliseconds(median), MaxMS: latencyReportMilliseconds(slowest),
		Pass: latencyBudgetFailure(group, median, slowest) == ""}
	for _, sample := range sorted {
		report.SortedMS = append(report.SortedMS, latencyReportMilliseconds(sample))
	}
	line, err := json.Marshal(report)
	if err != nil {
		return "", err
	}
	return "PERF_GROUP " + string(line), nil
}

// missingLatencyGroups fails unless every expected group was reported exactly once.
func missingLatencyGroups(reported, want []string) error {
	if len(reported) != len(want) {
		return fmt.Errorf("latency report has %d groups, want %d", len(reported), len(want))
	}
	for _, group := range want {
		if !slices.Contains(reported, group) {
			return fmt.Errorf("latency report is missing group %q", group)
		}
	}
	return nil
}

var latencyReportCIEnv = map[string]string{"GITHUB_ACTIONS": "true",
	"GITHUB_SHA": "0123456789abcdef0123456789abcdef01234567", "GITHUB_RUN_ATTEMPT": "2"}

func latencyReportEnv(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func latencyReportMS(v float64) time.Duration {
	return time.Duration(math.Round(v * float64(time.Millisecond)))
}

// scriptedLatencyClock returns a start time, then start plus the next scripted duration, for each measured call.
func scriptedLatencyClock(elapsed []time.Duration) func() time.Time {
	base := time.Unix(0, 0)
	calls := 0
	return func() time.Time {
		now := base
		if calls%2 == 1 {
			now = base.Add(elapsed[calls/2])
		}
		calls++
		return now
	}
}

func decodeLatencyReport(t *testing.T, line string) latencyGroupReport {
	t.Helper()
	payload, ok := strings.CutPrefix(line, "PERF_GROUP ")
	if !ok || strings.Contains(payload, "\n") {
		t.Fatalf("report line %q is not a single PERF_GROUP line", line)
	}
	var report latencyGroupReport
	if err := json.Unmarshal([]byte(payload), &report); err != nil {
		t.Fatalf("report is not JSON: %v", err)
	}
	return report
}

// TestLatencyReportBoundaryReportsUnroundedMilliseconds guards against a false visual pass. Samples just under the
// strict 300 ms median and 600 ms slowest budgets must not be reported as 300 and 600 ms next to pass=true.
func TestLatencyReportBoundaryReportsUnroundedMilliseconds(t *testing.T) {
	const query, results = "events (600 linked alerts)", 87600
	group := latencyReportGroups[0]
	samples := []time.Duration{299995000, 299995000, 299995000, 299995000, 599995000}
	for _, limits := range [][2]time.Duration{{300 * time.Millisecond, samples[4]}, {samples[0], 600 * time.Millisecond}} {
		if latencyBudgetFailure(group, limits[0], limits[1]) == "" {
			t.Fatalf("median=%v slowest=%v passed; want strict failure at the budget", limits[0], limits[1])
		}
	}
	line, err := latencyReportLine(group, query, samples, results, latencyReportEnv(latencyReportCIEnv))
	if err != nil {
		t.Fatal(err)
	}
	want := latencyGroupReport{Group: group, Query: query,
		Revision: latencyReportCIEnv["GITHUB_SHA"], Attempt: latencyReportCIEnv["GITHUB_RUN_ATTEMPT"], Results: results,
		SortedMS: []float64{299.995, 299.995, 299.995, 299.995, 599.995}, MedianMS: 299.995, MaxMS: 599.995, Pass: true}
	if got := decodeLatencyReport(t, line); !reflect.DeepEqual(got, want) {
		t.Fatalf("report = %+v, want %+v", got, want)
	}
}

// TestLatencyReportAC2ReplaysObservedTimings replays the exact observed JOOST-278 measurements (nanosecond
// durations, in observed order) through statisticsLatency and the report line.
func TestLatencyReportAC2ReplaysObservedTimings(t *testing.T) {
	const query, results = "events (600 linked alerts)", 87600
	cases := []struct {
		name            string
		group           string
		observed        []time.Duration
		median, slowest time.Duration
		reason          string
		sortedMS        []float64
		medianMS, maxMS float64
		display         string
	}{
		{name: "AC2 JOOST-278 filtered AC1 Ookla Carrier A tail fails slowest budget", group: latencyReportGroups[1],
			observed: []time.Duration{683222012, 149156541, 154548780, 146818621, 141301307},
			median:   149156541, slowest: 683222012, reason: "slowest",
			sortedMS: []float64{141.301307, 146.818621, 149.156541, 154.54878, 683.222012}, medianMS: 149.156541, maxMS: 683.222012,
			display: "149.16 683.22"},
		{name: "AC2 CI 156865417002 unfiltered AC1 primary engine median fails median budget", group: latencyReportGroups[0],
			observed: []time.Duration{88348657, 89534025, 915848869, 862984642, 861214828},
			median:   861214828, slowest: 915848869, reason: "typical query is too slow",
			sortedMS: []float64{88.348657, 89.534025, 861.214828, 862.984642, 915.848869}, medianMS: 861.214828, maxMS: 915.848869,
			display: "861.21 915.85"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			median, slowest, samples, err := statisticsLatency(func() error { calls++; return nil }, scriptedLatencyClock(tc.observed))
			if err != nil || calls != latencyAttempts {
				t.Fatalf("calls=%d err=%v; want %d calls without retry and no error", calls, err, latencyAttempts)
			}
			if !slices.Equal(samples, tc.observed) {
				t.Fatalf("samples = %v, want original samples in order %v", samples, tc.observed)
			}
			if median != tc.median || slowest != tc.slowest {
				t.Fatalf("median=%d ns slowest=%d ns, want %d ns and %d ns", median, slowest, tc.median, tc.slowest)
			}
			if failure := latencyBudgetFailure(tc.group, median, slowest); !strings.Contains(failure, tc.reason) {
				t.Fatalf("failure = %q, want reason containing %q", failure, tc.reason)
			}
			line, err := latencyReportLine(tc.group, query, samples, results, latencyReportEnv(latencyReportCIEnv))
			if err != nil {
				t.Fatal(err)
			}
			want := latencyGroupReport{Group: tc.group, Query: query,
				Revision: latencyReportCIEnv["GITHUB_SHA"], Attempt: latencyReportCIEnv["GITHUB_RUN_ATTEMPT"], Results: results,
				SortedMS: tc.sortedMS, MedianMS: tc.medianMS, MaxMS: tc.maxMS, Pass: false}
			assertLatencyReportLine(t, line, want, tc.display)
		})
	}
}

func assertLatencyReportLine(t *testing.T, line string, want latencyGroupReport, wantDisplay string) {
	t.Helper()
	got := decodeLatencyReport(t, line)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report = %+v, want %+v", got, want)
	}
	if display := fmt.Sprintf("%.2f %.2f", got.MedianMS, got.MaxMS); display != wantDisplay {
		t.Fatalf("median/max at display precision = %q, want %q", display, wantDisplay)
	}
}

func TestLatencyReportQueryFailureCannotPass(t *testing.T) {
	queryErr := errors.New("query failed")
	calls := 0
	_, _, samples, err := statisticsLatency(func() error {
		calls++
		if calls == 3 {
			return queryErr
		}
		return nil
	}, scriptedLatencyClock([]time.Duration{latencyReportMS(100), latencyReportMS(110), latencyReportMS(120), latencyReportMS(130), latencyReportMS(140)}))
	if !errors.Is(err, queryErr) || calls != 3 || len(samples) != 2 {
		t.Fatalf("err=%v calls=%d samples=%d; want the query error after 3 calls without retry", err, calls, len(samples))
	}
	if _, err := latencyReportLine(latencyReportGroups[0], "events (600 linked alerts)", samples, 87600, latencyReportEnv(latencyReportCIEnv)); err == nil {
		t.Fatal("a partial sample set produced a report")
	}
}

func TestLatencyReportMissingOrDuplicateGroupFails(t *testing.T) {
	want := latencyReportGroups[:]
	if err := missingLatencyGroups([]string{want[0]}, want); err == nil {
		t.Fatal("a missing group passed")
	}
	if err := missingLatencyGroups([]string{want[0], want[0]}, want); err == nil {
		t.Fatal("a duplicated group passed")
	}
	if err := missingLatencyGroups(nil, want); err == nil {
		t.Fatal("an empty report passed")
	}
	if err := missingLatencyGroups([]string{want[1], want[0]}, want); err != nil {
		t.Fatalf("both groups reported: %v", err)
	}
}

func TestLatencyReportGroupsAreDistinctACTags(t *testing.T) {
	if latencyReportGroups[0] == latencyReportGroups[1] {
		t.Fatal("unfiltered and filtered groups share a label")
	}
	for _, group := range latencyReportGroups {
		if !strings.HasPrefix(group, "AC1 ") {
			t.Fatalf("group %q lacks the AC1 tag", group)
		}
	}
	samples := []time.Duration{latencyReportMS(1), latencyReportMS(2), latencyReportMS(3), latencyReportMS(4), latencyReportMS(5)}
	if _, err := latencyReportLine("events (600 linked alerts)", "events", samples, 87600, latencyReportEnv(latencyReportCIEnv)); err == nil {
		t.Fatal("an unknown group was reported")
	}
}

func TestLatencyRunIdentityIsValidated(t *testing.T) {
	sha := latencyReportCIEnv["GITHUB_SHA"]
	for _, tc := range []struct {
		name              string
		env               map[string]string
		revision, attempt string
		wantErr           bool
	}{
		{name: "local", env: nil, revision: "local", attempt: "local"},
		{name: "ci", env: latencyReportCIEnv, revision: sha, attempt: "2"},
		{name: "ci without sha", env: map[string]string{"GITHUB_ACTIONS": "true"}, wantErr: true},
		{name: "unsafe sha", env: map[string]string{"GITHUB_SHA": "abc123;rm -rf", "GITHUB_RUN_ATTEMPT": "1"}, wantErr: true},
		{name: "zero attempt", env: map[string]string{"GITHUB_SHA": sha, "GITHUB_RUN_ATTEMPT": "0"}, wantErr: true},
		{name: "padded attempt", env: map[string]string{"GITHUB_SHA": sha, "GITHUB_RUN_ATTEMPT": "1\n"}, wantErr: true},
		{name: "signed attempt", env: map[string]string{"GITHUB_SHA": sha, "GITHUB_RUN_ATTEMPT": "+1"}, wantErr: true},
	} {
		revision, attempt, err := latencyRunIdentity(latencyReportEnv(tc.env))
		if (err != nil) != tc.wantErr || revision != tc.revision || attempt != tc.attempt {
			t.Fatalf("%s: got %q %q err=%v", tc.name, revision, attempt, err)
		}
		if err != nil && (strings.Contains(err.Error(), "rm -rf") || strings.Contains(err.Error(), "+1")) {
			t.Fatalf("%s: error echoes the rejected value: %v", tc.name, err)
		}
	}
}
