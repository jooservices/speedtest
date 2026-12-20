package errtrack

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

// slowTransport holds every event until release closes, like a slow or unreachable collector.
type slowTransport struct {
	recorder
	release chan struct{}
}

func (s *slowTransport) SendEvent(e *sentry.Event) {
	<-s.release
	s.recorder.SendEvent(e)
}

func testOutcome(id string) Outcome {
	return Outcome{Message: "GET /fixture/outcome answered 500", Fingerprint: []string{"GET", "/fixture/outcome", "500"},
		Tags:    map[string]string{"route": "/fixture/outcome", "method": "GET", "status": "500"},
		Context: map[string]any{"request_id": id, "stage": "store", "reason": "dependency", "raw_error": "password=hunter2"}}
}

func TestExportOutcomeWhenDisabled(t *testing.T) {
	if _, err := Init(Options{}); err != nil {
		t.Fatal(err)
	}
	if got := ExportOutcome(testOutcome("disabled-id")); got != ExportDisabled {
		t.Fatalf("export = %q, want %q", got, ExportDisabled)
	}
}

func TestOutcomeUsesContextNotTagsOrFingerprint(t *testing.T) {
	rec := start(t)
	if got := ExportOutcome(testOutcome("abc123def456")); got != ExportQueued {
		t.Fatalf("export = %q, want %q", got, ExportQueued)
	}
	if !FlushOutcomes(time.Second) {
		t.Fatal("outcome queue did not drain")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.events) != 1 {
		t.Fatalf("events = %d, want 1", len(rec.events))
	}
	event := rec.events[0]
	outcome := event.Contexts[OutcomeContext]
	if outcome["request_id"] != "abc123def456" || outcome["stage"] != "store" || outcome["raw_error"] != nil {
		t.Fatalf("outcome context = %v", outcome)
	}
	if _, tagged := event.Tags["request_id"]; tagged || strings.Join(event.Fingerprint, " ") != "GET /fixture/outcome 500" {
		t.Fatalf("tags %v fingerprint %v", event.Tags, event.Fingerprint)
	}
}

func TestOutcomeQueueIsBoundedWhenTheCollectorIsSlow(t *testing.T) {
	slow, release := startSlowCollector(t)
	queued, dropped := exportUntilFull(t)
	// The sender holds at most one outcome and the queue the rest; the overflow is reported, never waited for.
	if dropped == 0 || queued > outcomeQueueSize+1 {
		t.Fatalf("queued=%d dropped=%d", queued, dropped)
	}
	if FlushOutcomes(10 * time.Millisecond) {
		t.Fatal("flush reported an empty queue while the collector was stalled")
	}
	release()
	if !FlushOutcomes(2 * time.Second) {
		t.Fatal("queue did not drain after the collector recovered")
	}
	slow.mu.Lock()
	defer slow.mu.Unlock()
	if len(slow.events) != queued {
		t.Fatalf("delivered %d of %d queued outcomes", len(slow.events), queued)
	}
}

func TestScrubKeepsOnlyOutcomeContextFields(t *testing.T) {
	event := Scrub(&sentry.Event{Contexts: map[string]sentry.Context{
		OutcomeContext: {"request_id": "abc", "route": "/fixture/outcome", "stage": "password=hunter2", "duration_ms": int64(7), "path": "/fixture/private/x?token=1"},
		"device":       {"name": "host"},
	}})
	outcome := event.Contexts[OutcomeContext]
	if len(event.Contexts) != 1 || outcome["path"] != nil || outcome["duration_ms"] != int64(7) || strings.Contains(fmt.Sprint(outcome), "hunter2") {
		t.Fatalf("scrubbed contexts = %v", event.Contexts)
	}
}

func TestOutcomesDoNotMixWithConcurrentEvents(t *testing.T) {
	rec := start(t)
	const workers = 20
	sendConcurrently(workers)
	if !FlushOutcomes(2 * time.Second) {
		t.Fatal("outcome queue did not drain")
	}
	outcomes, unrelated := classifyEvents(t, rec)
	if outcomes != workers || unrelated != workers {
		t.Fatalf("outcomes=%d unrelated=%d, want %d each", outcomes, unrelated, workers)
	}
}

func TestCaptureOutcomeWithoutHubSendsNothing(t *testing.T) {
	rec := start(t)
	previous := outcomeHub.Swap(nil)
	t.Cleanup(func() { outcomeHub.Store(previous) })
	captureOutcome(testOutcome("no-hub"))
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.events) != 0 {
		t.Fatalf("events without a hub = %d, want 0", len(rec.events))
	}
}

func TestInitFlushDrainsQueuedOutcomes(t *testing.T) {
	rec := &recorder{}
	flush, err := Init(Options{DSN: "https://public@sentry.example.test/1", Component: "center", SampleRate: 1, Transport: rec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { enabled = false })
	if got := ExportOutcome(testOutcome("flush-id")); got != ExportQueued {
		t.Fatalf("export = %q, want %q", got, ExportQueued)
	}
	flush()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.events) != 1 {
		t.Fatalf("events after flush = %d, want 1", len(rec.events))
	}
}

// startSlowCollector turns tracking on with a collector that holds events until the returned release is called.
func startSlowCollector(t *testing.T) (*slowTransport, func()) {
	t.Helper()
	slow := &slowTransport{release: make(chan struct{})}
	if _, err := Init(Options{DSN: "https://public@sentry.example.test/1", Component: "center", SampleRate: 1, Transport: slow}); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { close(slow.release) }) }
	t.Cleanup(func() { release(); FlushOutcomes(time.Second); enabled = false })
	return slow, release
}

// exportUntilFull exports more outcomes than the queue holds and fails if any export waits for the collector.
func exportUntilFull(t *testing.T) (int, int) {
	t.Helper()
	queued, dropped := 0, 0
	for i := 0; i < outcomeQueueSize+8; i++ {
		started := time.Now()
		switch ExportOutcome(testOutcome(fmt.Sprintf("id%d", i))) {
		case ExportQueued:
			queued++
		case ExportDropped:
			dropped++
		}
		if time.Since(started) > 100*time.Millisecond {
			t.Fatal("export waited for the collector")
		}
	}
	return queued, dropped
}

// sendConcurrently exports outcomes and captures unrelated messages from parallel goroutines.
func sendConcurrently(workers int) {
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); ExportOutcome(testOutcome("concurrent-id")) }()
		go func() {
			defer wg.Done()
			CaptureMessage("unrelated job failure", []string{"unrelated"}, map[string]string{"job": "alerts"})
		}()
	}
	wg.Wait()
}

// classifyEvents counts outcome and unrelated events and fails on any event carrying the other kind's data.
func classifyEvents(t *testing.T, rec *recorder) (int, int) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	outcomes, unrelated := 0, 0
	for _, e := range rec.events {
		if e.Message == "unrelated job failure" {
			unrelated++
			assertUnrelatedEvent(t, e)
			continue
		}
		outcomes++
		assertOutcomeOnly(t, e)
	}
	return outcomes, unrelated
}

func assertUnrelatedEvent(t *testing.T, e *sentry.Event) {
	t.Helper()
	if _, hasOutcome := e.Contexts[OutcomeContext]; hasOutcome || e.Tags["route"] != "" || strings.Join(e.Fingerprint, " ") != "unrelated" {
		t.Fatalf("outcome data leaked into an unrelated event: %+v", e)
	}
}

func assertOutcomeOnly(t *testing.T, e *sentry.Event) {
	t.Helper()
	if _, hasOutcome := e.Contexts[OutcomeContext]; !hasOutcome || e.Tags["job"] != "" || strings.Join(e.Fingerprint, " ") != "GET /fixture/outcome 500" {
		t.Fatalf("unrelated data leaked into an outcome: %+v", e)
	}
}
