package runloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentconfig "github.com/jooservices/speedtest/internal/agent/config"
	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
	"github.com/jooservices/speedtest/internal/agent/report"
)

const replayDiagnosticMessage = "measurement diagnostic"

// replayDiagnosticKeys is the complete set of fields a diagnostic record may carry.
var replayDiagnosticKeys = map[string]bool{
	"time": true, "level": true, "msg": true, "id": true, "stage": true,
	"exitFamily": true, "cliVersion": true, "retryCount": true, "firstFailureClass": true,
}

// replayLogs is a goroutine-safe JSON log sink backed by a bytes.Buffer.
type replayLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *replayLogs) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *replayLogs) records(t *testing.T, msg string) []map[string]any {
	t.Helper()
	r.mu.Lock()
	text := r.buf.String()
	r.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

type replayStep func(context.Context, engine.Options) (engine.Result, error)

type replayRunner interface {
	Run(context.Context, engine.Options) (engine.Result, error)
}

// replayEngine plays scripted attempts in order and records every attempt.
type replayEngine struct {
	mu      sync.Mutex
	steps   []replayStep
	options []engine.Options
}

func (r *replayEngine) fake() fakeEngine { return fakeEngine{run: r.next} }

func (r *replayEngine) next(ctx context.Context, o engine.Options) (engine.Result, error) {
	r.mu.Lock()
	n := len(r.options)
	r.options = append(r.options, o)
	r.mu.Unlock()
	if n >= len(r.steps) {
		return failStep(engine.Execution)(ctx, o)
	}
	return r.steps[n](ctx, o)
}

func (r *replayEngine) attempts() []engine.Options {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]engine.Options(nil), r.options...)
}

func failStep(class engine.ErrorClass) replayStep {
	return func(context.Context, engine.Options) (engine.Result, error) {
		err := &engine.RunError{Class: class}
		return engine.Result{Error: err.Error()}, err
	}
}

func limitedStep(context.Context, engine.Options) (engine.Result, error) {
	return engine.Result{Error: "Too many requests"}, &engine.RunError{Class: engine.RateLimited}
}

// delegateStep produces a valid measurement from the bootstrap fake binary.
func delegateStep(orig replayRunner) replayStep {
	return func(ctx context.Context, o engine.Options) (engine.Result, error) { return orig.Run(ctx, o) }
}

func startReplayLoop(t *testing.T, cfg agentconfig.Config) (*Loop, *replayLogs) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	logs := &replayLogs{}
	l, err := New(cfg, parseURL(t, server.URL), strings.Repeat("a", 32), "test", slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, logs
}

func replaySpooledIDs(t *testing.T, l *Loop, wantFailed []bool) []string {
	t.Helper()
	rows, err := l.spool.Peek(10)
	if err != nil || len(rows) != len(wantFailed) {
		t.Fatalf("spooled results = %d, want %d (err=%v)", len(rows), len(wantFailed), err)
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		if failed := string(row.Status) == string(report.StatusFailed); failed != wantFailed[i] {
			t.Fatalf("result %d failed=%v, want %v", i, failed, wantFailed[i])
		}
		ids[i] = string(row.ID)
	}
	return ids
}

// replayDiagnostics requires exactly one diagnostic per spooled result and returns them in spool order.
func replayDiagnostics(t *testing.T, logs *replayLogs, ids []string) []map[string]any {
	t.Helper()
	records := logs.records(t, replayDiagnosticMessage)
	if len(records) != len(ids) {
		t.Fatalf("diagnostics = %d, want %d", len(records), len(ids))
	}
	byID := make(map[string]map[string]any, len(records))
	for _, rec := range records {
		id, _ := rec["id"].(string)
		if _, dup := byID[id]; dup || id == "" {
			t.Fatalf("duplicate or missing diagnostic id %q", id)
		}
		assertReplayDiagnosticFields(t, rec)
		byID[id] = rec
	}
	ordered := make([]map[string]any, len(ids))
	for i, id := range ids {
		rec, ok := byID[id]
		if !ok {
			t.Fatalf("spooled result %d has no matching diagnostic", i)
		}
		ordered[i] = rec
	}
	if n := len(logs.records(t, "result spooled")); n != len(ids) {
		t.Fatalf("spool events = %d, want %d", n, len(ids))
	}
	return ordered
}

func assertReplayDiagnosticFields(t *testing.T, rec map[string]any) {
	t.Helper()
	for _, key := range []string{"stage", "exitFamily", "cliVersion", "retryCount"} {
		if _, ok := rec[key]; !ok {
			t.Fatalf("diagnostic missing field %q", key)
		}
	}
	for key := range rec {
		if !replayDiagnosticKeys[key] {
			t.Fatalf("diagnostic has unexpected field %q", key)
		}
	}
}

func assertReplayRetry(t *testing.T, rec map[string]any, wantCount int, wantFirst string) {
	t.Helper()
	// JSON numbers decode as float64; a missing field, another type, or a
	// fractional value fails the exact comparison instead of being truncated.
	got, ok := rec["retryCount"].(float64)
	if !ok || got != float64(wantCount) {
		t.Fatalf("retryCount = %v (%T), want integer %d", rec["retryCount"], rec["retryCount"], wantCount)
	}
	first, has := rec["firstFailureClass"]
	if wantFirst == "" && has {
		t.Fatalf("unexpected firstFailureClass %v", first)
	}
	if wantFirst != "" && first != wantFirst {
		t.Fatalf("firstFailureClass = %v, want %s", first, wantFirst)
	}
}

func TestScheduledFailureThenEligibleRunLogsOneDiagnosticPerResult(t *testing.T) {
	for _, class := range []engine.ErrorClass{engine.Execution, engine.NoRoute} {
		t.Run(string(class), func(t *testing.T) {
			l, logs := startReplayLoop(t, bootstrap(t))
			script := &replayEngine{steps: []replayStep{failStep(class), delegateStep(l.cfg.engine)}}
			l.cfg.engine = script.fake()
			if err := l.Run(t.Context()); err == nil {
				t.Fatal("engine failure was lost")
			}
			if err := l.Run(t.Context()); err != nil {
				t.Fatalf("subsequent eligible run failed: %v", err)
			}
			if n := len(script.attempts()); n != 2 {
				t.Fatalf("attempts = %d, want 2", n)
			}
			ids := replaySpooledIDs(t, l, []bool{true, false})
			for _, rec := range replayDiagnostics(t, logs, ids) {
				assertReplayRetry(t, rec, 0, "")
			}
		})
	}
}

func TestScheduledPinnedFailureFallsBackOnce(t *testing.T) {
	cfg := bootstrap(t)
	cfg.ServerID = 4242
	l, logs := startReplayLoop(t, cfg)
	script := &replayEngine{steps: []replayStep{failStep(engine.ServerUnavailable), delegateStep(l.cfg.engine)}}
	l.cfg.engine = script.fake()
	if err := l.Run(t.Context()); err != nil {
		t.Fatalf("fallback run failed: %v", err)
	}
	attempts := script.attempts()
	if len(attempts) != 2 || attempts[0].ServerID != 4242 || attempts[1].ServerID != 0 {
		t.Fatalf("attempts = %+v, want pinned then automatic", attempts)
	}
	ids := replaySpooledIDs(t, l, []bool{false})
	assertReplayRetry(t, replayDiagnostics(t, logs, ids)[0], 1, string(engine.ServerUnavailable))
}

func assertRateLimitWindowOpen(t *testing.T, l *Loop, fixed time.Time) {
	t.Helper()
	if !l.rateLimits.Blocked("ookla") {
		t.Fatal("provider limit did not open a backoff window")
	}
	if deadline, ok := l.rateLimits.Deadline("ookla"); !ok || !deadline.After(fixed) {
		t.Fatalf("backoff deadline = %v (recorded=%v), want after fixed clock %v", deadline, ok, fixed)
	}
}

func TestScheduledProviderLimitSkipsNextRunWithoutDuplicate(t *testing.T) {
	l, logs := startReplayLoop(t, bootstrap(t))
	fixed := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	l.rateLimits = report.NewRateLimitGate(report.RateLimitBackoffConfig{Initial: time.Minute, Max: time.Minute, Factor: 2}, func() time.Time { return fixed })
	script := &replayEngine{steps: []replayStep{limitedStep}}
	l.cfg.engine = script.fake()
	if err := l.Run(t.Context()); err == nil {
		t.Fatal("rate-limited engine error was lost")
	}
	assertRateLimitWindowOpen(t, l, fixed)
	if err := l.Run(t.Context()); err != nil {
		t.Fatalf("skipped run returned error: %v", err)
	}
	if n := len(script.attempts()); n != 1 {
		t.Fatalf("attempts = %d, want 1", n)
	}
	if n := len(logs.records(t, "skipping scheduled test during rate-limit backoff")); n != 1 {
		t.Fatalf("skip events = %d, want 1", n)
	}
	ids := replaySpooledIDs(t, l, []bool{true})
	assertReplayRetry(t, replayDiagnostics(t, logs, ids)[0], 0, "")
	rows, err := l.spool.Peek(10)
	if err != nil || len(rows) != 1 || string(rows[0].FailureClass) != "rate_limited" {
		t.Fatalf("rate-limited result = %+v err=%v", rows, err)
	}
}

// fallbackPathRunner fakes netpath path resolution per call and forwards
// resolved calls to the scripted engine, so real engine attempts stay countable.
type fallbackPathRunner struct {
	mu       sync.Mutex
	script   *replayEngine
	pathFail []bool
	calls    int
}

func (f *fallbackPathRunner) Run(ctx context.Context, o engine.Options) (netpath.RunResult, error) {
	f.mu.Lock()
	n := f.calls
	f.calls++
	f.mu.Unlock()
	if n < len(f.pathFail) && f.pathFail[n] {
		return netpath.RunResult{}, &netpath.PathError{Err: errors.New("fake resolver: binding unavailable")}
	}
	m, err := f.script.next(ctx, o)
	return netpath.RunResult{Measurement: m, PublicIP: "203.0.113.7"}, err
}

func (f *fallbackPathRunner) ListServers(context.Context) ([]engine.ServerOption, error) {
	return nil, nil
}

type fallbackPathOutcome struct {
	out      netpath.RunResult
	err      error
	attempts []engine.Options
	diag     map[string]any
}

// runFallbackPath drives the pinned-server fallback against a fake resolver and
// returns the run outcome, the engine attempts and the emitted diagnostic record.
func runFallbackPath(t *testing.T, pathFail []bool, steps ...replayStep) fallbackPathOutcome {
	t.Helper()
	script := &replayEngine{steps: steps}
	runner := &fallbackPathRunner{script: script, pathFail: pathFail}
	out, err := runWithServerFallbackForEngine(t.Context(), runner, 4242, time.Second, false)
	diag, finalErr := finishMeasurementRun(&out, err)
	if (finalErr == nil) != (err == nil) {
		t.Fatal("diagnostic normalization changed the run outcome")
	}
	logs := &replayLogs{}
	slog.New(slog.NewJSONHandler(logs, nil)).Info(diagMessage, measurementDiagnosticAttrs("fallback-path", out.RetryFrom, diag)...)
	records := logs.records(t, replayDiagnosticMessage)
	if len(records) != 1 {
		t.Fatalf("diagnostics = %d, want 1", len(records))
	}
	assertReplayDiagnosticFields(t, records[0])
	return fallbackPathOutcome{out: out, err: err, attempts: script.attempts(), diag: records[0]}
}

func assertFallbackPathUncounted(t *testing.T, got fallbackPathOutcome) {
	t.Helper()
	if !isNetworkPathError(got.err) {
		t.Fatal("run error is not the typed network path error")
	}
	if got.out.RetryFrom != "" {
		t.Fatalf("RetryFrom = %q, want empty", got.out.RetryFrom)
	}
	if got.diag["stage"] != diagStageNetworkPath || got.diag["exitFamily"] != diagFamilyPathUnavailable {
		t.Fatalf("diagnostic stage/family = %v/%v, want network path", got.diag["stage"], got.diag["exitFamily"])
	}
	if hasFallbackAutoSelectionWarning(got.out.Warnings) {
		t.Fatalf("Warnings = %q, want no automatic-selection warning", got.out.Warnings)
	}
	assertReplayRetry(t, got.diag, 0, "")
}

const fallbackAutoSelectionWarning = "Pinned server was unreachable; the engine selected a server automatically."

func hasFallbackAutoSelectionWarning(warnings []string) bool {
	for _, w := range warnings {
		if w == fallbackAutoSelectionWarning {
			return true
		}
	}
	return false
}

func TestFallbackPathFirstResolutionFailureSkipsEngine(t *testing.T) {
	got := runFallbackPath(t, []bool{true})
	if n := len(got.attempts); n != 0 {
		t.Fatalf("engine attempts = %d, want 0", n)
	}
	assertFallbackPathUncounted(t, got)
}

func TestFallbackPathResolutionFailureDoesNotCountRetry(t *testing.T) {
	got := runFallbackPath(t, []bool{false, true}, failStep(engine.ServerUnavailable))
	if len(got.attempts) != 1 || got.attempts[0].ServerID != 4242 {
		t.Fatalf("engine attempts = %+v, want only the pinned attempt", got.attempts)
	}
	assertFallbackPathUncounted(t, got)
}

func TestFallbackPathEngineRetryKeepsRetryCount(t *testing.T) {
	okStep := func(context.Context, engine.Options) (engine.Result, error) { return engine.Result{}, nil }
	for name, second := range map[string]replayStep{"success": okStep, "engine_failure": failStep(engine.Execution)} {
		t.Run(name, func(t *testing.T) {
			got := runFallbackPath(t, nil, failStep(engine.ServerUnavailable), second)
			if (got.err == nil) != (name == "success") || isNetworkPathError(got.err) {
				t.Fatal("fallback outcome does not match the scripted engine attempt")
			}
			if len(got.attempts) != 2 || got.attempts[0].ServerID != 4242 || got.attempts[1].ServerID != 0 {
				t.Fatalf("engine attempts = %+v, want pinned then automatic", got.attempts)
			}
			if got.out.RetryFrom != engine.ServerUnavailable {
				t.Fatalf("RetryFrom = %q, want %q", got.out.RetryFrom, engine.ServerUnavailable)
			}
			if !hasFallbackAutoSelectionWarning(got.out.Warnings) {
				t.Fatalf("Warnings = %q, want automatic-selection warning", got.out.Warnings)
			}
			assertReplayRetry(t, got.diag, 1, string(engine.ServerUnavailable))
		})
	}
}

func TestScheduledSlotFailureThenSuccessKeepsSlotEvidenceAndOneDiagnosticPerResult(t *testing.T) {
	for _, class := range []engine.ErrorClass{engine.Execution, engine.NoRoute} {
		t.Run(string(class), func(t *testing.T) {
			l, logs := startReplayLoop(t, bootstrap(t))
			script := &replayEngine{steps: []replayStep{failStep(class), delegateStep(l.cfg.engine)}}
			named := l.cfg
			named.name = "ookla"
			named.engine = script.fake()
			l.engineConfigs = map[string]measurementConfig{"ookla": named}

			first := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
			second := first.Add(7 * time.Minute)
			slots := []struct {
				at       time.Time
				revision string
			}{{first, "2.1"}, {second, "3.1"}}

			l.revision = slots[0].revision
			if err := l.RunSlot(t.Context(), slotTestSchedule(slots[0].revision), slots[0].at); err == nil {
				t.Fatal("scheduled engine failure was lost")
			}
			if n := len(script.attempts()); n != 1 {
				t.Fatalf("attempts after failed slot = %d, want 1 (named engine not called)", n)
			}
			replaySpooledIDs(t, l, []bool{true})

			l.revision = slots[1].revision
			if err := l.RunSlot(t.Context(), slotTestSchedule(slots[1].revision), slots[1].at); err != nil {
				t.Fatalf("next scheduled slot failed: %v", err)
			}
			if n := len(script.attempts()); n != 2 {
				t.Fatalf("attempts = %d, want 2", n)
			}

			ids := replaySpooledIDs(t, l, []bool{true, false})
			rows := slotTestResults(t, l)
			if len(rows) != len(slots) {
				t.Fatalf("stored results = %d, want %d", len(rows), len(slots))
			}
			for i, want := range slots {
				got := rows[i].Slot
				if got == nil {
					t.Fatalf("result %d lost its slot evidence", i)
				}
				if got.Revision != want.revision || got.Minute != unixMinute(want.at) {
					t.Fatalf("result %d slot = %+v, want revision %q minute %v", i, *got, want.revision, unixMinute(want.at))
				}
			}
			for _, rec := range replayDiagnostics(t, logs, ids) {
				assertReplayRetry(t, rec, 0, "")
			}
		})
	}
}
