package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/nodes"
	"github.com/jooservices/speedtest/internal/center/telemetry"
	"github.com/jooservices/speedtest/internal/shared/errtrack"
)

const outcomeSentinel = "sentinel-hunter2-secret"

// outcomeStore serves the agent API and answers Config with a test-controlled function.
type outcomeStore struct {
	stubAgentStore
	config func(context.Context) (map[string]any, error)
}

func (s outcomeStore) Config(ctx context.Context, _ string) (map[string]any, error) {
	return s.config(ctx)
}

type outcomeHarness struct {
	handler http.Handler
	logs    *bytes.Buffer
	tel     *telemetry.Telemetry
	auth    *fakeNodeCredentialService
}

func newOutcomeHarness(store agentapi.Store) outcomeHarness {
	logs := &bytes.Buffer{}
	tel := telemetry.New("test")
	auth := &fakeNodeCredentialService{}
	handler := NewHandler(Options{NodeCredentials: auth, AgentAPI: store, Telemetry: tel, Release: "1.2.3-test",
		Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	return outcomeHarness{handler: handler, logs: logs, tel: tel, auth: auth}
}

// get asks for the agent config with a secret in the query and the credential, which must never be recorded.
func (h outcomeHarness) get(ctx context.Context, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/agent/config?token="+outcomeSentinel, nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+outcomeSentinel)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, req)
	return w
}

func outcomeLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if fields["msg"] == "http request" && fields["level"] == "ERROR" {
			lines = append(lines, fields)
		}
	}
	return lines
}

func outcomeEvents(rec *eventRecorder) []*sentry.Event {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var events []*sentry.Event
	for _, e := range rec.events {
		if e.Contexts[errtrack.OutcomeContext] != nil {
			events = append(events, e)
		}
	}
	return events
}

func eventForRoute(t *testing.T, rec *eventRecorder, route string) *sentry.Event {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, e := range rec.events {
		if e.Tags["route"] == route && len(e.Fingerprint) == 3 {
			return e
		}
	}
	t.Fatalf("no outcome event for %s", route)
	return nil
}

func serverErrorCount(t *testing.T, tel *telemetry.Telemetry) float64 {
	t.Helper()
	families, err := tel.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() != "http_requests_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "status_class" && label.GetValue() == "5xx" {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// assertOutcomeLog checks the single server-error line: fixed fields only, never the client-supplied request ID.
func assertOutcomeLog(t *testing.T, output, clientID string, status int, stage, reason string) {
	t.Helper()
	lines := outcomeLines(t, output)
	if len(lines) != 1 {
		t.Fatalf("outcome lines = %d, want 1 in %q", len(lines), output)
	}
	line := lines[0]
	if id, _ := line["request_id"].(string); id == "" || id == clientID {
		t.Fatalf("outcome request_id = %v", line["request_id"])
	}
	if line["status"] != float64(status) || line["stage"] != stage || line["reason"] != reason {
		t.Fatalf("outcome = %v", line)
	}
	assertSafeOutcomeLine(t, line)
}

func assertSafeOutcomeLine(t *testing.T, line map[string]any) {
	t.Helper()
	for _, field := range []string{"path", "remote_addr"} {
		if _, ok := line[field]; ok {
			t.Fatalf("outcome line carries %s: %v", field, line)
		}
	}
	if _, ok := line["duration_ms"].(float64); !ok {
		t.Fatalf("duration_ms = %T(%v), want a JSON number", line["duration_ms"], line["duration_ms"])
	}
}

func assertGenericProblem(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	var body problemResponse
	if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		body.Type != "/problems/servererror" || body.TraceID != w.Header().Get(requestIDHeader) || strings.Contains(w.Body.String(), outcomeSentinel) {
		t.Fatalf("response %d %s", w.Code, w.Body.String())
	}
}

func failingConfig(context.Context) (map[string]any, error) {
	return nil, errors.New("down " + outcomeSentinel)
}

func TestAC1ServerErrorOutcomesCorrelateAcrossLogEventsAndMetricsIntegration(t *testing.T) {
	rec := trackErrors(t)
	cause := ""
	h := newOutcomeHarness(outcomeStore{config: configFailingWith(&cause)})
	before := serverErrorCount(t, h.tel)
	want := triggerControlledFailures(t, h, &cause)
	if got := serverErrorCount(t, h.tel) - before; got != 3 {
		t.Fatalf("5xx counter rose by %v, want 3", got)
	}
	if !errtrack.FlushOutcomes(2 * time.Second) {
		t.Fatal("outcome queue did not drain")
	}
	lines, events := outcomeLines(t, h.logs.String()), outcomeEvents(rec)
	if len(lines) != 3 || len(events) != 3 {
		t.Fatalf("lines=%d events=%d, want 3 each", len(lines), len(events))
	}
	assertOutcomesCorrelate(t, lines, events, want)
	assertNoSentinel(t, h.logs.String(), events)
}

func TestAC2RepeatedServerErrorKeepsFingerprintWithNewRequestID(t *testing.T) {
	rec := trackErrors(t)
	h := newOutcomeHarness(outcomeStore{config: failingConfig})
	h.get(context.Background(), nil)
	firstSeries := metricSeries(t, h.tel)
	h.get(context.Background(), map[string]string{requestIDHeader: "client_chosen_" + "id"})
	assertSameMetricSeries(t, firstSeries, metricSeries(t, h.tel))
	if !errtrack.FlushOutcomes(2 * time.Second) {
		t.Fatal("outcome queue did not drain")
	}
	assertRepeatedOutcomeEvents(t, outcomeEvents(rec))
}

func TestAC1HealthyConditionalConfigRecordsNoOutcomeIntegration(t *testing.T) {
	rec := trackErrors(t)
	h := newOutcomeHarness(outcomeStore{config: func(context.Context) (map[string]any, error) { return map[string]any{"revision": "1.1"}, nil }})
	first := h.get(context.Background(), nil)
	second := h.get(context.Background(), map[string]string{"If-None-Match": first.Header().Get("ETag")})
	if first.Code != http.StatusOK || second.Code != http.StatusNotModified {
		t.Fatalf("statuses %d then %d", first.Code, second.Code)
	}
	errtrack.FlushOutcomes(2 * time.Second)
	if len(outcomeLines(t, h.logs.String())) != 0 || len(outcomeEvents(rec)) != 0 || serverErrorCount(t, h.tel) != 0 {
		t.Fatal("a healthy request produced a server-error outcome")
	}
}

func TestCanceledAndExpiredRequestsRecordReasonAndRecover(t *testing.T) {
	if _, err := errtrack.Init(errtrack.Options{}); err != nil {
		t.Fatal(err)
	}
	h := newOutcomeHarness(outcomeStore{config: contextAwareConfig})
	for _, ctx := range doneContexts(t) {
		assertGenericProblem(t, h.get(ctx, nil))
	}
	if w := h.get(context.Background(), nil); w.Code != http.StatusOK {
		t.Fatalf("recovery status %d", w.Code)
	}
	assertCancellationOutcomes(t, outcomeLines(t, h.logs.String()))
}

// blockingTransport holds events until release closes, like a slow or unreachable collector.
type blockingTransport struct {
	eventRecorder
	release chan struct{}
}

func (b *blockingTransport) SendEvent(e *sentry.Event) {
	<-b.release
	b.eventRecorder.SendEvent(e)
}

func TestAC3SlowCollectorDoesNotDelayServerErrorsIntegration(t *testing.T) {
	slow, release := startBlockedCollector(t)
	h := newOutcomeHarness(outcomeStore{config: failingConfig})
	before := serverErrorCount(t, h.tel)
	sendFailuresWithin(t, h, 2, time.Second)
	assertOutcomeExports(t, h.logs.String(), errtrack.ExportQueued, 2)
	assertServerErrorDelta(t, h.tel, before, 2)
	// Both events are still pending while the collector is stalled.
	if errtrack.FlushOutcomes(20*time.Millisecond) || slow.count() != 0 {
		t.Fatalf("delivered %d while the collector was stalled", slow.count())
	}
	release()
	if !errtrack.FlushOutcomes(2*time.Second) || slow.count() != 2 {
		t.Fatalf("delivered %d of 2 outcomes", slow.count())
	}
	// A second flush sends nothing new and the request count is unchanged: nothing is counted twice.
	if !errtrack.FlushOutcomes(100*time.Millisecond) || slow.count() != 2 {
		t.Fatalf("delivered %d after a second flush", slow.count())
	}
	assertServerErrorDelta(t, h.tel, before, 2)
}

func TestOutcomeValuesStayWithinFixedLists(t *testing.T) {
	failure := &requestFailure{}
	failure.note("made_up_stage", "password=x")
	failure.note(stageAuth, agentapi.ReasonDependency)
	if stage, reason := failure.values(); stage != unclassified || reason != unclassified {
		t.Fatalf("values = %s/%s", stage, reason)
	}
	if safeMethod("BREW") != "other" || safeMethod(http.MethodGet) != http.MethodGet {
		t.Fatal("method folding")
	}
	ctx := context.WithValue(context.WithValue(context.Background(), requestIDKey{}, "client-chosen-id"), generatedRequestIDKey{}, false)
	if id := outcomeRequestID(ctx); id == "client-chosen-id" || id == "" {
		t.Fatalf("client id reused: %q", id)
	}
	ctx = context.WithValue(ctx, generatedRequestIDKey{}, true)
	if outcomeRequestID(ctx) != "client-chosen-id" {
		t.Fatal("server-generated id not reused")
	}
}

func TestAgentCredentialLookupFailureIsDistinctAndRecovers(t *testing.T) {
	if _, err := errtrack.Init(errtrack.Options{}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	h := newOutcomeHarness(outcomeStore{config: countingConfig(&reads)})
	runCredentialSteps(t, h)
	assertSingleOutcome(t, h.logs.String(), map[string]any{"stage": stageAuth, "reason": agentapi.ReasonDependency, "status": float64(500)})
	if reads != 1 {
		t.Fatalf("config read %d times, want only after recovery", reads)
	}
	// A missing agent store answers 503 with its own stage, never auth.
	unavailable := newOutcomeHarness(nil)
	if w := unavailable.get(context.Background(), nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing store status %d", w.Code)
	}
	assertSingleOutcome(t, unavailable.logs.String(), map[string]any{"stage": unclassified, "status": float64(503)})
}

func TestPanicOutcomeUsesSafeMethodAndServerRequestID(t *testing.T) {
	rec := trackErrors(t)
	const clientID = "client_chosen_panic_id"
	var logs bytes.Buffer
	w := servePanic(t, &logs, clientID)
	if w.Code != http.StatusInternalServerError || w.Header().Get(requestIDHeader) != clientID {
		t.Fatalf("response %d with request id %q; the transport contract changed", w.Code, w.Header().Get(requestIDHeader))
	}
	errtrack.FlushOutcomes(2 * time.Second)
	assertPanicLinesShareSafeID(t, logs.String())
	if strings.Contains(logs.String(), clientID) || strings.Contains(logs.String(), "BREW") {
		t.Fatal("the client request ID or raw method reached the log")
	}
	assertEventMethodsFolded(t, rec)
}

func TestFailureRequestIDOutsideARequestFailure(t *testing.T) {
	generated := context.WithValue(context.WithValue(context.Background(), requestIDKey{}, "server-made-id"), generatedRequestIDKey{}, true)
	if got := failureRequestID(generated); got != "server-made-id" {
		t.Fatalf("server-generated id = %q, want it reused", got)
	}
	clientCtx := context.WithValue(context.Background(), requestIDKey{}, "client-chosen-id")
	if got := failureRequestID(clientCtx); got == "" || got == "client-chosen-id" {
		t.Fatalf("client id = %q, want a fresh opaque id", got)
	}
}

// configFailingWith answers Config according to *cause: a store error, an unencodable value or a healthy config.
func configFailingWith(cause *string) func(context.Context) (map[string]any, error) {
	return func(context.Context) (map[string]any, error) {
		switch *cause {
		case "store":
			return nil, errors.New("query failed password=" + outcomeSentinel)
		case "encoding":
			return map[string]any{"bad": make(chan int)}, nil
		}
		return map[string]any{"revision": "1.1"}, nil
	}
}

// triggerControlledFailures causes one store, one encoding and one credential-lookup failure and maps each
// response's request ID to the stage/reason its outcome must carry.
func triggerControlledFailures(t *testing.T, h outcomeHarness, cause *string) map[string]string {
	t.Helper()
	expected := map[string]string{"store": "store/dependency", "encoding": "encode/encoding", "dependency": "auth/dependency"}
	want := map[string]string{}
	for _, next := range []string{"store", "encoding", "dependency"} {
		*cause, h.auth.authErr = next, nil
		if next == "dependency" {
			h.auth.authErr = errors.New("auth database down " + outcomeSentinel)
		}
		w := h.get(context.Background(), nil)
		assertGenericProblem(t, w)
		want[w.Header().Get(requestIDHeader)] = expected[next]
	}
	return want
}

// assertOutcomesCorrelate joins every outcome line to exactly one event by request ID.
func assertOutcomesCorrelate(t *testing.T, lines []map[string]any, events []*sentry.Event, want map[string]string) {
	t.Helper()
	byID := map[any]*sentry.Event{}
	for _, e := range events {
		byID[e.Contexts[errtrack.OutcomeContext]["request_id"]] = e
	}
	for _, line := range lines {
		assertSafeOutcomeLine(t, line)
		assertLineMatchesEvent(t, line, byID, want)
	}
}

func assertLineMatchesEvent(t *testing.T, line map[string]any, byID map[any]*sentry.Event, want map[string]string) {
	t.Helper()
	id, _ := line["request_id"].(string)
	stage, _ := line["stage"].(string)
	reason, _ := line["reason"].(string)
	event := byID[id]
	if want[id] == "" || want[id] != stage+"/"+reason || event == nil || line["release"] != "1.2.3-test" || line["error_tracking"] != errtrack.ExportQueued {
		t.Fatalf("outcome line %v does not match a response or event", line)
	}
	assertOutcomeEvent(t, event, stage, reason)
}

func assertOutcomeEvent(t *testing.T, event *sentry.Event, stage, reason string) {
	t.Helper()
	outcome := event.Contexts[errtrack.OutcomeContext]
	if outcome["stage"] != stage || outcome["reason"] != reason || outcome["release"] != "1.2.3-test" ||
		strings.Join(event.Fingerprint, " ") != "GET /api/agent/config 500" || event.Tags["request_id"] != "" {
		t.Fatalf("event %v / %v / %v", outcome, event.Fingerprint, event.Tags)
	}
}

func assertNoSentinel(t *testing.T, logs string, events []*sentry.Event) {
	t.Helper()
	serialized, err := json.Marshal(events)
	if err != nil || strings.Contains(string(serialized), outcomeSentinel) || strings.Contains(logs, outcomeSentinel) {
		t.Fatalf("a secret reached logs or events (marshal err %v)", err)
	}
}

// contextAwareConfig fails with the request context's error and otherwise returns a healthy config.
func contextAwareConfig(ctx context.Context) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"revision": "1.1"}, nil
}

// doneContexts returns an already canceled and an already expired request context, in that order.
func doneContexts(t *testing.T) []context.Context {
	t.Helper()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(stop)
	return []context.Context{canceled, expired}
}

func assertCancellationOutcomes(t *testing.T, lines []map[string]any) {
	t.Helper()
	if len(lines) != 2 || lines[0]["reason"] != agentapi.ReasonCanceled || lines[1]["reason"] != agentapi.ReasonDeadline {
		t.Fatalf("outcomes = %v", lines)
	}
	for _, line := range lines {
		if line["stage"] != agentapi.StageStore || line["error_tracking"] != errtrack.ExportDisabled || line["release"] != "1.2.3-test" {
			t.Fatalf("outcome = %v", line)
		}
	}
}

// countingConfig returns a healthy config and counts how often it was read.
func countingConfig(reads *int) func(context.Context) (map[string]any, error) {
	return func(context.Context) (map[string]any, error) {
		*reads++
		return map[string]any{"revision": "1.1"}, nil
	}
}

// runCredentialSteps sends a bad credential, a failed credential lookup and a recovered request, in that order.
func runCredentialSteps(t *testing.T, h outcomeHarness) {
	t.Helper()
	steps := []struct {
		name   string
		err    error
		status int
	}{
		{"bad credential", nodes.ErrInvalidAuth, http.StatusUnauthorized},
		{"credential lookup down", errors.New("credential lookup failed"), http.StatusInternalServerError},
		{"recovered", nil, http.StatusOK},
	}
	for _, step := range steps {
		h.auth.authErr = step.err
		if w := h.get(context.Background(), nil); w.Code != step.status {
			t.Fatalf("%s: status %d, want %d", step.name, w.Code, step.status)
		}
	}
}

// assertSingleOutcome expects exactly one outcome line whose fields equal want.
func assertSingleOutcome(t *testing.T, logs string, want map[string]any) {
	t.Helper()
	lines := outcomeLines(t, logs)
	if len(lines) != 1 {
		t.Fatalf("outcomes = %v, want exactly one", lines)
	}
	for key, value := range want {
		if lines[0][key] != value {
			t.Fatalf("outcome %s = %v, want %v in %v", key, lines[0][key], value, lines[0])
		}
	}
}

// servePanic sends a non-standard method with a client-chosen request ID to a handler that panics.
func servePanic(t *testing.T, logs *bytes.Buffer, clientID string) *httptest.ResponseRecorder {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	panicking := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })
	handler := withRequestID(logRequests(recoverPanics(panicking, logger), logger, "1.2.3-test"))
	req := httptest.NewRequest("BREW", "/fixture/panic", nil)
	req.Header.Set(requestIDHeader, clientID)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

// panicLogLine returns the "request panic recovered" line, or nil when there is none.
func panicLogLine(logs string) map[string]any {
	var found map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) == nil && fields["msg"] == "request panic recovered" {
			found = fields
		}
	}
	return found
}

// assertPanicLinesShareSafeID checks the panic line and the outcome line use the folded method and one server ID.
func assertPanicLinesShareSafeID(t *testing.T, logs string) {
	t.Helper()
	panicLine, outcome := panicLogLine(logs), outcomeLines(t, logs)
	if panicLine == nil || len(outcome) != 1 {
		t.Fatalf("panic line %v, outcomes %v", panicLine, outcome)
	}
	if panicLine["method"] != "other" || outcome[0]["method"] != "other" ||
		panicLine["request_id"] != outcome[0]["request_id"] || outcome[0]["stage"] != stagePanic {
		t.Fatalf("panic line %v, outcome %v", panicLine, outcome)
	}
}

func assertEventMethodsFolded(t *testing.T, rec *eventRecorder) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, e := range rec.events {
		if e.Tags["method"] != "other" {
			t.Fatalf("event method tag %q", e.Tags["method"])
		}
	}
}

// A disabled or unreachable collector changes nothing for the client: same problem response, an outcome line that
// says the event was not sent, and the usual 5xx count.
func TestAC3DisabledCollectorKeepsOutcomeAndHTTPSemanticsIntegration(t *testing.T) {
	rec := trackErrors(t)
	if _, err := errtrack.Init(errtrack.Options{}); err != nil {
		t.Fatal(err)
	}
	h := newOutcomeHarness(outcomeStore{config: failingConfig})
	before := serverErrorCount(t, h.tel)
	sendFailuresWithin(t, h, 2, time.Second)
	assertOutcomeExports(t, h.logs.String(), errtrack.ExportDisabled, 2)
	assertServerErrorDelta(t, h.tel, before, 2)
	errtrack.FlushOutcomes(time.Second)
	if got := len(outcomeEvents(rec)); got != 0 {
		t.Fatalf("a disabled collector received %d events", got)
	}
}

// metricSeries lists every request metric series by name and labels and fails if a label carries the sentinel.
func metricSeries(t *testing.T, tel *telemetry.Telemetry) map[string]bool {
	t.Helper()
	families, err := tel.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]bool{}
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "http_request") {
			continue
		}
		for _, metric := range family.GetMetric() {
			key := family.GetName()
			for _, label := range metric.GetLabel() {
				if strings.Contains(label.GetValue(), outcomeSentinel) {
					t.Fatalf("metric label %s carries a secret", label.GetName())
				}
				key += "{" + label.GetName() + "=" + label.GetValue() + "}"
			}
			series[key] = true
		}
	}
	return series
}

// assertSameMetricSeries fails when a repeated failure created any new request metric series.
func assertSameMetricSeries(t *testing.T, before, after map[string]bool) {
	t.Helper()
	if len(before) == 0 || len(after) != len(before) {
		t.Fatalf("request metric series changed from %d to %d", len(before), len(after))
	}
	for key := range after {
		if !before[key] {
			t.Fatalf("repeated failure added metric series %s", key)
		}
	}
}

// assertRepeatedOutcomeEvents expects two events with one fingerprint and two distinct server request IDs.
func assertRepeatedOutcomeEvents(t *testing.T, events []*sentry.Event) {
	t.Helper()
	if len(events) != 2 || strings.Join(events[0].Fingerprint, " ") != strings.Join(events[1].Fingerprint, " ") {
		t.Fatalf("events = %d", len(events))
	}
	first, second := events[0].Contexts[errtrack.OutcomeContext]["request_id"], events[1].Contexts[errtrack.OutcomeContext]["request_id"]
	if first == second || second == "client_chosen_id" {
		t.Fatalf("request ids %v and %v", first, second)
	}
}

// startBlockedCollector turns tracking on with a collector that holds events until release is called; cleanup
// releases it and turns tracking off again.
func startBlockedCollector(t *testing.T) (*blockingTransport, func()) {
	t.Helper()
	slow := &blockingTransport{release: make(chan struct{})}
	if _, err := errtrack.Init(errtrack.Options{DSN: "https://public@sentry.example.test/1", Component: "center", SampleRate: 1, Transport: slow}); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { close(slow.release) }) }
	t.Cleanup(func() { release(); _, _ = errtrack.Init(errtrack.Options{}) })
	return slow, release
}

// sendFailuresWithin sends count failing requests, checks each answer is the generic problem and that all of them
// finish within limit.
func sendFailuresWithin(t *testing.T, h outcomeHarness, count int, limit time.Duration) {
	t.Helper()
	started := time.Now()
	for i := 0; i < count; i++ {
		assertGenericProblem(t, h.get(context.Background(), nil))
	}
	if time.Since(started) > limit {
		t.Fatal("server errors waited for the collector")
	}
}

// assertOutcomeExports expects exactly count safe outcome lines, each with the given error_tracking result.
func assertOutcomeExports(t *testing.T, logs, export string, count int) {
	t.Helper()
	lines := outcomeLines(t, logs)
	if len(lines) != count {
		t.Fatalf("outcome lines = %d, want %d", len(lines), count)
	}
	for _, line := range lines {
		assertSafeOutcomeLine(t, line)
		if line["error_tracking"] != export {
			t.Fatalf("outcome = %v, want error_tracking %q", line, export)
		}
	}
}

// assertServerErrorDelta checks the existing 5xx request counter rose by exactly want since before.
func assertServerErrorDelta(t *testing.T, tel *telemetry.Telemetry, before, want float64) {
	t.Helper()
	if got := serverErrorCount(t, tel) - before; got != want {
		t.Fatalf("5xx counter rose by %v, want %v", got, want)
	}
}

func TestOutcomeLinksCallerResponseIDByDigestOnly(t *testing.T) {
	rec := trackErrors(t)
	h := newOutcomeHarness(outcomeStore{config: failingConfig})
	const callerID = "caller_reported_4711"
	supplied := h.get(context.Background(), map[string]string{requestIDHeader: callerID})
	generated := h.get(context.Background(), nil)
	if supplied.Header().Get(requestIDHeader) != callerID {
		t.Fatalf("response X-Request-ID = %q, want the caller's value", supplied.Header().Get(requestIDHeader))
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, h.logs.String())
	if len(lines) != 2 {
		t.Fatalf("outcome lines = %d, want 2", len(lines))
	}
	digest := sha256Hex(callerID)
	assertDigestLine(t, lines[0], digest, callerID)
	if _, linked := lines[1]["response_id_sha256"]; linked || lines[1]["request_id"] != generated.Header().Get(requestIDHeader) {
		t.Fatalf("a server-generated response ID must be the request_id, without a digest: %v", lines[1])
	}
	assertDigestNotExported(t, h, outcomeEvents(rec), callerID, digest)
}

func TestPanicOutcomeLinksCallerResponseIDByDigest(t *testing.T) {
	trackErrors(t)
	const clientID = "client_chosen_panic_id"
	var logs bytes.Buffer
	if w := servePanic(t, &logs, clientID); w.Header().Get(requestIDHeader) != clientID {
		t.Fatalf("response X-Request-ID = %q", w.Header().Get(requestIDHeader))
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, logs.String())
	if len(lines) != 1 {
		t.Fatalf("outcome lines = %d, want 1", len(lines))
	}
	assertDigestLine(t, lines[0], sha256Hex(clientID), clientID)
	panicLine := panicLogLine(logs.String())
	if panicLine == nil || panicLine["response_id_sha256"] != lines[0]["response_id_sha256"] || strings.Contains(logs.String(), clientID) {
		t.Fatalf("the panic record must carry the same digest as the outcome: %v", panicLine)
	}
}

func TestDuplicateRequestIDHeadersGetNoDigest(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	failing := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	req := httptest.NewRequest(http.MethodGet, "/fixture/failure", nil)
	req.Header.Add(requestIDHeader, "duplicate_one_0001")
	req.Header.Add(requestIDHeader, "duplicate_two_0002")
	w := httptest.NewRecorder()
	withRequestID(logRequests(failing, logger, "test-release")).ServeHTTP(w, req)
	lines := outcomeLines(t, logs.String())
	if len(lines) != 1 || lines[0]["request_id"] != w.Header().Get(requestIDHeader) {
		t.Fatalf("duplicate-ID outcome = %v", lines)
	}
	if _, linked := lines[0]["response_id_sha256"]; linked || strings.Contains(logs.String(), "duplicate_") {
		t.Fatalf("duplicate caller IDs leaked into the outcome: %v", lines[0])
	}
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// assertDigestLine expects the caller's response ID only as its digest, next to a different server request ID.
func assertDigestLine(t *testing.T, line map[string]any, digest, callerID string) {
	t.Helper()
	if line["response_id_sha256"] != digest || line["request_id"] == callerID || line["request_id"] == "" {
		t.Fatalf("caller response ID outcome = %v", line)
	}
}

// assertDigestNotExported keeps the caller value and its digest out of Sentry, metric labels and raw logs, and
// checks both outcomes still share one fingerprint group.
func assertDigestNotExported(t *testing.T, h outcomeHarness, events []*sentry.Event, callerID, digest string) {
	t.Helper()
	serialized, err := json.Marshal(events)
	if err != nil || len(events) != 2 || strings.Join(events[0].Fingerprint, " ") != strings.Join(events[1].Fingerprint, " ") {
		t.Fatalf("events = %d err=%v", len(events), err)
	}
	series := metricSeries(t, h.tel)
	for _, value := range []string{callerID, digest} {
		if strings.Contains(string(serialized), value) {
			t.Fatal("a Sentry event carries the caller response ID or its digest")
		}
		for key := range series {
			if strings.Contains(key, value) {
				t.Fatalf("metric series %s carries the caller response ID or its digest", key)
			}
		}
	}
	if strings.Contains(h.logs.String(), callerID) {
		t.Fatal("the caller response ID reached the log in raw form")
	}
}

// serveStreamPanic runs the production middleware order around a handler that optionally commits a 200 and part of
// a body before it panics, like a progress stream.
func serveStreamPanic(t *testing.T, logs *bytes.Buffer, tel *telemetry.Telemetry, callerID string, commit bool) *httptest.ResponseRecorder {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if commit {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("progress\n"))
		}
		panic("stream failed")
	})
	req := httptest.NewRequest(http.MethodGet, "/fixture/stream", nil)
	if callerID != "" {
		req.Header.Set(requestIDHeader, callerID)
	}
	w := httptest.NewRecorder()
	tel.Middleware(withRequestID(logRequests(recoverPanics(handler, logger), logger, "test-release"))).ServeHTTP(w, req)
	return w
}

// assertPanicLink checks the panic record: a caller-supplied response ID only as its digest, a generated one as the
// request_id itself.
func assertPanicLink(t *testing.T, logs, responseID string, supplied bool) {
	t.Helper()
	line := panicLogLine(logs)
	encoded, err := json.Marshal(line)
	if line == nil || err != nil {
		t.Fatalf("no panic record: %v", err)
	}
	digest, linked := line["response_id_sha256"]
	if supplied && (digest != sha256Hex(responseID) || strings.Contains(string(encoded), responseID)) {
		t.Fatalf("caller-supplied panic record = %v", line)
	}
	if !supplied && (linked || line["request_id"] != responseID) {
		t.Fatalf("server-generated panic record = %v", line)
	}
}

func accessLogStatus(t *testing.T, logs string) any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) == nil && fields["msg"] == "http request" && fields["level"] == "INFO" {
			return fields["status"]
		}
	}
	return nil
}

func TestCommittedResponsePanicKeepsCallerLinkByDigest(t *testing.T) {
	trackErrors(t)
	for _, callerID := range []string{"caller_stream_4711", ""} {
		var logs bytes.Buffer
		tel := telemetry.New("test")
		w := serveStreamPanic(t, &logs, tel, callerID, true)
		errtrack.FlushOutcomes(2 * time.Second)
		if w.Code != http.StatusOK || len(outcomeLines(t, logs.String())) != 0 || serverErrorCount(t, tel) != 0 {
			t.Fatalf("committed 200 changed: status %d", w.Code)
		}
		if got := accessLogStatus(t, logs.String()); got != float64(http.StatusOK) {
			t.Fatalf("access log status = %v, want 200", got)
		}
		if strings.Contains(logs.String(), "/fixture/stream") || (callerID != "" && strings.Contains(logs.String(), callerID)) {
			t.Fatal("a panicked request logged its raw path or caller ID")
		}
		assertPanicLink(t, logs.String(), w.Header().Get(requestIDHeader), callerID != "")
	}
}

func TestPreCommitPanicStillYieldsOneLinkedOutcome(t *testing.T) {
	trackErrors(t)
	const callerID = "caller_precommit_4711"
	var logs bytes.Buffer
	tel := telemetry.New("test")
	w := serveStreamPanic(t, &logs, tel, callerID, false)
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, logs.String())
	if w.Code != http.StatusInternalServerError || len(lines) != 1 || serverErrorCount(t, tel) != 1 {
		t.Fatalf("pre-commit panic: status %d, outcomes %d", w.Code, len(lines))
	}
	assertDigestLine(t, lines[0], sha256Hex(callerID), callerID)
	assertPanicLink(t, logs.String(), callerID, true)
	if panicLogLine(logs.String())["request_id"] != lines[0]["request_id"] {
		t.Fatal("the panic record and the outcome must share one diagnostic ID")
	}
}
