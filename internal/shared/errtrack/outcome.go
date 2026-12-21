package errtrack

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/getsentry/sentry-go"
)

// OutcomeContext names the non-indexed event context that carries one failed request's diagnostics. Its values are
// never tags or fingerprint parts, so per-request IDs create neither new issues nor searchable labels.
const OutcomeContext = "http_outcome"

// outcomeFields are the only keys an outcome context keeps after Scrub.
var outcomeFields = map[string]bool{"request_id": true, "method": true, "route": true, "status": true, "stage": true,
	"reason": true, "duration_ms": true, "release": true}

// Export results tell the log what happened to an outcome's event, so events Sentry never receives are visible.
const (
	ExportDisabled = "disabled"
	ExportQueued   = "queued"
	ExportDropped  = "dropped"
)

const (
	// outcomeQueueSize bounds memory while Sentry is slow or unreachable.
	outcomeQueueSize    = 64
	outcomeFlushTimeout = 2 * time.Second
)

// Outcome is one failed request, already reduced to fixed, low-cardinality values.
type Outcome struct {
	Message     string
	Fingerprint []string
	Tags        map[string]string
	Context     map[string]any
}

var (
	outcomeQueue   = make(chan Outcome, outcomeQueueSize)
	outcomeSender  sync.Once
	outcomePending atomic.Int64
	// outcomeHub is the hub Init configured, copied before any request runs. The sender clones it for every event and
	// never pushes a scope onto the shared global hub that request and job goroutines use at the same time.
	outcomeHub atomic.Pointer[sentry.Hub]
)

// ExportOutcome hands an outcome to the single background sender and never waits for Sentry. It reports
// ExportDisabled, ExportQueued or ExportDropped when the queue is full.
func ExportOutcome(o Outcome) string {
	if !enabled {
		return ExportDisabled
	}
	outcomeSender.Do(func() { go sendOutcomes() })
	outcomePending.Add(1)
	select {
	case outcomeQueue <- o:
		return ExportQueued
	default:
		outcomePending.Add(-1)
		return ExportDropped
	}
}

// sendOutcomes is the only sender. It lives as long as the process, so the goroutine count stays at one.
func sendOutcomes() {
	for o := range outcomeQueue {
		captureOutcome(o)
		outcomePending.Add(-1)
	}
}

func captureOutcome(o Outcome) {
	base := outcomeHub.Load()
	if base == nil {
		return
	}
	hub := base.Clone()
	hub.ConfigureScope(func(scope *sentry.Scope) {
		for k, v := range o.Tags {
			scope.SetTag(k, v)
		}
		scope.SetFingerprint(o.Fingerprint)
		scope.SetContext(OutcomeContext, o.Context)
	})
	hub.CaptureMessage(o.Message)
}

// FlushOutcomes waits up to timeout until every queued outcome has reached the transport.
func FlushOutcomes(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for outcomePending.Load() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// outcomeContexts keeps only the outcome context and only its fixed keys, redacting any text value.
func outcomeContexts(contexts map[string]sentry.Context) map[string]sentry.Context {
	outcome, ok := contexts[OutcomeContext]
	if !ok {
		return nil
	}
	safe := sentry.Context{}
	for key, value := range outcome {
		if !outcomeFields[key] {
			continue
		}
		if text, isText := value.(string); isText {
			value = redact(text)
		}
		safe[key] = value
	}
	return map[string]sentry.Context{OutcomeContext: safe}
}
