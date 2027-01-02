package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/shared/errtrack"
)

// Stages and reasons owned by the HTTP layer; the agent API defines the store-side ones.
const (
	stageAuth    = "auth"
	stagePanic   = "panic"
	reasonPanic  = "panic"
	unclassified = "unclassified"
)

// failureStages and failureReasons are the only values an outcome may carry; anything else is "unclassified".
var (
	failureStages = map[string]bool{stageAuth: true, stagePanic: true, agentapi.StageStore: true, agentapi.StageConfigQuery: true,
		agentapi.StageConfigDecode: true, agentapi.StageReleaseLookup: true, agentapi.StageEncode: true}
	failureReasons = map[string]bool{reasonPanic: true, agentapi.ReasonCanceled: true, agentapi.ReasonDeadline: true,
		agentapi.ReasonDependency: true, agentapi.ReasonEncoding: true}
)

type requestFailureKey struct{}

// requestFailure holds what one request needs for its outcome: the first failure noted and one opaque request ID
// shared by the outcome line, its Sentry event and any panic log line.
type requestFailure struct {
	mu        sync.Mutex
	stage     string
	reason    string
	requestID string
	recovered bool
}

func withRequestFailure(ctx context.Context, failure *requestFailure) context.Context {
	return context.WithValue(agentapi.WithFailureObserver(ctx, failure.note), requestFailureKey{}, failure)
}

func (f *requestFailure) note(stage, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recovered = f.recovered || stage == stagePanic
	if f.stage == "" {
		f.stage, f.reason = stage, reason
	}
}

func (f *requestFailure) values() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fixedValue(failureStages, f.stage), fixedValue(failureReasons, f.reason)
}

// id creates the request's outcome ID once, so every record of the same failure carries it.
func (f *requestFailure) id(ctx context.Context) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.requestID == "" {
		f.requestID = outcomeRequestID(ctx)
	}
	return f.requestID
}

// failureRequestID is the shared outcome ID inside logRequests and a fresh opaque ID anywhere else.
func failureRequestID(ctx context.Context) string {
	if failure, ok := ctx.Value(requestFailureKey{}).(*requestFailure); ok {
		return failure.id(ctx)
	}
	return outcomeRequestID(ctx)
}

func fixedValue(values map[string]bool, value string) string {
	if values[value] {
		return value
	}
	return unclassified
}

// serverOutcome is everything recorded about one failed request: no path, query, remote address, header or error
// text. A caller-supplied response ID is logged only as its SHA-256 (withResponseIDLink).
type serverOutcome struct {
	requestID, method, route, release, stage, reason string
	status                                           int
	durationMS                                       int64
}

func newServerOutcome(r *http.Request, status int, duration time.Duration, release string, failure *requestFailure) serverOutcome {
	stage, reason := failure.values()
	requestID := failure.id(r.Context())
	return serverOutcome{requestID: requestID, method: safeMethod(r.Method), route: routeLabel(r.URL.Path),
		release: release, stage: stage, reason: reason, status: status, durationMS: duration.Milliseconds()}
}

// reportServerError writes the outcome's log line and hands its event to error tracking without waiting. The
// error_tracking field (queued, dropped or disabled) accounts for every event Sentry may not receive.
func reportServerError(ctx context.Context, logger *slog.Logger, o serverOutcome) {
	status := strconv.Itoa(o.status)
	export := errtrack.ExportOutcome(errtrack.Outcome{
		Message:     fmt.Sprintf("%s %s answered %d", o.method, o.route, o.status),
		Fingerprint: []string{o.method, o.route, status},
		Tags:        map[string]string{"route": o.route, "method": o.method, "status": status},
		Context: map[string]any{"request_id": o.requestID, "method": o.method, "route": o.route, "status": o.status,
			"stage": o.stage, "reason": o.reason, "duration_ms": o.durationMS, "release": o.release},
	})
	withResponseIDLink(ctx, logger, o.requestID).ErrorContext(ctx, "http request",
		slog.String("request_id", o.requestID),
		slog.String("method", o.method),
		slog.String("route", o.route),
		slog.Int("status", o.status),
		slog.Int64("duration_ms", o.durationMS),
		slog.String("release", o.release),
		slog.String("stage", o.stage),
		slog.String("reason", o.reason),
		slog.String("error_tracking", export),
	)
}

// safeMethod keeps standard methods and folds anything else into "other", as the request metrics do.
func safeMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "other"
	}
}

// outcomeRequestID returns the request ID when the server generated it, so the client's trace_id joins the
// outcome. A client-supplied ID is never recorded raw; a fresh opaque ID is used instead, and the outcome log line
// carries only the SHA-256 of the client value (responseIDDigest).
func outcomeRequestID(ctx context.Context) string {
	if generated, _ := ctx.Value(generatedRequestIDKey{}).(bool); generated {
		return requestIDFromContext(ctx)
	}
	return newRequestID()
}

// responseIDDigest links the X-Request-ID a failed response returned to its outcome without recording the value: the
// lowercase hexadecimal SHA-256 of the exact response ID, only when the caller supplied it (it then differs from the
// outcome's own ID). Request IDs are opaque, non-secret values; the digest shows equality only and is neither
// authentication nor proof that the ID is unique. It is written only to failure log records (withResponseIDLink).
func responseIDDigest(ctx context.Context, outcomeID string) string {
	responseID := requestIDFromContext(ctx)
	if responseID == "" || responseID == outcomeID {
		return ""
	}
	sum := sha256.Sum256([]byte(responseID))
	return hex.EncodeToString(sum[:])
}

// panicked reports whether recoverPanics handled a panic in this request, whatever was noted before it.
func (f *requestFailure) panicked() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recovered
}

// withResponseIDLink adds the response ID digest to a failure record when the caller supplied the response ID.
func withResponseIDLink(ctx context.Context, logger *slog.Logger, diagnosticID string) *slog.Logger {
	if digest := responseIDDigest(ctx, diagnosticID); digest != "" {
		return logger.With(slog.String("response_id_sha256", digest))
	}
	return logger
}

// reportSafeOutcome writes one sanitized non-5xx access line for a canceled list that committed no 5xx
// and for a panic after a committed non-5xx status. Nothing here is handed to error tracking. Status is
// whatever the handler committed, including 0 when it committed none. A caller-supplied response ID is
// linked only as response_id_sha256.
func reportSafeOutcome(ctx context.Context, logger *slog.Logger, o serverOutcome) {
	withResponseIDLink(ctx, logger, o.requestID).InfoContext(ctx, "http request",
		slog.String("request_id", o.requestID),
		slog.String("method", o.method),
		slog.String("route", o.route),
		slog.Int("status", o.status),
		slog.Int64("duration_ms", o.durationMS),
		slog.String("release", o.release),
		slog.String("stage", o.stage),
		slog.String("reason", o.reason),
	)
}
