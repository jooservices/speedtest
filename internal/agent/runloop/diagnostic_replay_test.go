package runloop

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	agentconfig "github.com/jooservices/speedtest/internal/agent/config"
	"github.com/jooservices/speedtest/internal/agent/engine"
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
	if got, _ := rec["retryCount"].(float64); int(got) != wantCount {
		t.Fatalf("retryCount = %v, want %d", rec["retryCount"], wantCount)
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

func TestScheduledProviderLimitSkipsNextRunWithoutDuplicate(t *testing.T) {
	cfg := bootstrap(t)
	t.Setenv("SPEEDTEST_RATE_LIMIT_BACKOFF_INITIAL", "2s")
	t.Setenv("SPEEDTEST_RATE_LIMIT_BACKOFF_MAX", "2s")
	t.Setenv("SPEEDTEST_RATE_LIMIT_BACKOFF_FACTOR", "2")
	t.Setenv("SPEEDTEST_RATE_LIMIT_BACKOFF_JITTER", "0")
	l, logs := startReplayLoop(t, cfg)
	script := &replayEngine{steps: []replayStep{limitedStep}}
	l.cfg.engine = script.fake()
	if err := l.Run(t.Context()); err == nil {
		t.Fatal("rate-limited engine error was lost")
	}
	if !l.rateLimits.Blocked("ookla") {
		t.Fatal("provider limit did not open a backoff window")
	}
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
