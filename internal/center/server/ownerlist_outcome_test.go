package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/ownerapi"
	"github.com/jooservices/speedtest/internal/center/telemetry"
	"github.com/jooservices/speedtest/internal/shared/errtrack"
)

// scriptedNodes and scriptedResults stub the two list reads. Every other method keeps the fakes' behavior,
// so a detail read still goes through writeOwnerError.
type scriptedNodes struct {
	fakeOwnerNodes
	fail func(context.Context) error
}

func (s *scriptedNodes) List(ctx context.Context, page, size int) ([]map[string]any, int, error) {
	if s.fail != nil {
		if err := s.fail(ctx); err != nil {
			return nil, 0, err
		}
	}
	return s.fakeOwnerNodes.List(ctx, page, size)
}

type scriptedResults struct {
	fakeOwnerResults
	fail func(context.Context) error
}

func (s *scriptedResults) ListResults(ctx context.Context, filter ownerapi.ResultFilter, page, size int) ([]map[string]any, int, error) {
	if s.fail != nil {
		if err := s.fail(ctx); err != nil {
			return nil, 0, err
		}
	}
	return s.fakeOwnerResults.ListResults(ctx, filter, page, size)
}

const (
	ownerListCallerID    = "caller_list_4711"
	ownerListSecretQuery = "?token=" + outcomeSentinel
)

type ownerListFixture struct {
	rec     *eventRecorder
	logs    bytes.Buffer
	tel     *telemetry.Telemetry
	nodes   *scriptedNodes
	results *scriptedResults
	handler http.Handler
}

func newOwnerListFixture(t *testing.T) *ownerListFixture {
	t.Helper()
	f := &ownerListFixture{rec: trackErrors(t), tel: telemetry.New("test"), nodes: &scriptedNodes{}, results: &scriptedResults{}}
	f.handler = newNodeHandler(Options{
		OwnerNodes: f.nodes, OwnerResults: f.results, NodeCredentials: &fakeNodeCredentialService{},
		Logger: slog.New(slog.NewJSONHandler(&f.logs, nil)), Release: "1.2.3-test", Telemetry: f.tel,
	})
	return f
}

func TestOwnerListCanceledDeadlineAndDependency(t *testing.T) {
	f := newOwnerListFixture(t)
	t.Run("canceled_client_or_sibling", f.canceledClientOrSibling)
	t.Run("deadline", f.deadline)
	t.Run("dependency", f.dependency)
	t.Run("live_context_canceled_store", f.liveContextCanceledStore)
	t.Run("safe_linked_identity", f.safeLinkedIdentity)
	t.Run("unrelated_detail_stays_a_server_error", f.unrelatedDetailStaysAServerError)
}

func (f *ownerListFixture) canceledClientOrSibling(t *testing.T) {
	f.logs.Reset()
	before, eventsBefore := serverErrorCount(t, f.tel), f.rec.count()
	f.nodes.fail = func(ctx context.Context) error { return ctx.Err() }
	f.results.fail = func(context.Context) error { return errors.New("sibling store " + outcomeSentinel) }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	nodeRec := serveOwnerList(f.handler, "/api/nodes"+ownerListSecretQuery, ctx, ownerListCallerID)
	resultRec := serveOwnerList(f.handler, "/api/results"+ownerListSecretQuery, ctx, "")
	if nodeRec.Code == http.StatusInternalServerError || resultRec.Code == http.StatusInternalServerError ||
		nodeRec.Body.Len() != 0 || resultRec.Body.Len() != 0 {
		t.Fatalf("canceled lists: nodes %d %q results %d %q", nodeRec.Code, nodeRec.Body.String(), resultRec.Code, resultRec.Body.String())
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := requestLines(t, f.logs.String())
	if len(lines) != 2 || f.rec.count() != eventsBefore || serverErrorCount(t, f.tel) != before {
		t.Fatalf("canceled lists produced a server error: lines %d events %d→%d 5xx %v→%v", len(lines), eventsBefore, f.rec.count(), before, serverErrorCount(t, f.tel))
	}
	assertCancellationLine(t, lines[0], "/api/nodes", ownerListCallerID)
	assertCancellationLine(t, lines[1], "/api/results", "")
	if resultRec.Header().Get(requestIDHeader) != lines[1]["request_id"] {
		t.Fatalf("server-generated id = %v, response %q", lines[1]["request_id"], resultRec.Header().Get(requestIDHeader))
	}
	assertNoLeak(t, f.logs.String(), ownerListCallerID)
}

func (f *ownerListFixture) deadline(t *testing.T) {
	f.logs.Reset()
	before, eventsBefore := serverErrorCount(t, f.tel), f.rec.count()
	fail := func(ctx context.Context) error { return ctx.Err() }
	f.nodes.fail, f.results.fail = fail, fail
	ctx, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	for _, path := range []string{"/api/nodes" + ownerListSecretQuery, "/api/results" + ownerListSecretQuery} {
		got := serveOwnerList(f.handler, path, ctx, "")
		assertGenericProblem(t, got)
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, f.logs.String())
	if len(lines) != 2 || f.rec.count()-eventsBefore != 2 || serverErrorCount(t, f.tel)-before != 2 {
		t.Fatalf("deadline outcomes: lines %d events %d 5xx delta %v", len(lines), f.rec.count()-eventsBefore, serverErrorCount(t, f.tel)-before)
	}
	for _, line := range lines {
		assertClassifiedListLine(t, line, agentapi.ReasonDeadline)
	}
	assertNoLeak(t, f.logs.String(), "")
}

func (f *ownerListFixture) dependency(t *testing.T) {
	f.logs.Reset()
	before, eventsBefore := serverErrorCount(t, f.tel), f.rec.count()
	fail := func(context.Context) error { return errors.New("dependency " + outcomeSentinel) }
	f.nodes.fail, f.results.fail = fail, fail
	for _, path := range []string{"/api/nodes" + ownerListSecretQuery, "/api/results" + ownerListSecretQuery} {
		got := serveOwnerList(f.handler, path, context.Background(), "")
		assertGenericProblem(t, got)
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, f.logs.String())
	if len(lines) != 2 || f.rec.count()-eventsBefore != 2 || serverErrorCount(t, f.tel)-before != 2 {
		t.Fatalf("dependency outcomes: lines %d events %d 5xx delta %v", len(lines), f.rec.count()-eventsBefore, serverErrorCount(t, f.tel)-before)
	}
	for _, line := range lines {
		assertClassifiedListLine(t, line, agentapi.ReasonDependency)
	}
	assertNoLeak(t, f.logs.String(), "")
}

func (f *ownerListFixture) liveContextCanceledStore(t *testing.T) {
	f.logs.Reset()
	before, eventsBefore := serverErrorCount(t, f.tel), f.rec.count()
	const browserID = "0123456789abcdef0123456789abcdef"
	fail := func(context.Context) error { return context.Canceled }
	f.nodes.fail, f.results.fail = fail, fail
	for _, path := range []string{"/api/nodes" + ownerListSecretQuery, "/api/results" + ownerListSecretQuery} {
		got := serveOwnerList(f.handler, path, context.Background(), browserID)
		assertGenericProblem(t, got)
		if got.Body.Len() == 0 {
			t.Fatalf("live-context store cancel committed no body on %s", path)
		}
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, f.logs.String())
	if len(lines) != 2 || f.rec.count()-eventsBefore != 2 || serverErrorCount(t, f.tel)-before != 2 {
		t.Fatalf("live-context canceled store: lines %d events %d 5xx delta %v", len(lines), f.rec.count()-eventsBefore, serverErrorCount(t, f.tel)-before)
	}
	assertLiveContextLines(t, lines, browserID)
	assertNoLeak(t, f.logs.String(), browserID)
}

func assertLiveContextLines(t *testing.T, lines []map[string]any, browserID string) {
	t.Helper()
	routes := map[string]bool{}
	for _, line := range lines {
		assertClassifiedListLine(t, line, agentapi.ReasonDependency)
		if line["reason"] == agentapi.ReasonCanceled || line["response_id_sha256"] != sha256Hex(browserID) || line["request_id"] == browserID {
			t.Fatalf("live-context link = %v", line)
		}
		route, _ := line["route"].(string)
		routes[route] = true
	}
	if !routes["/api/nodes"] || !routes["/api/results"] {
		t.Fatalf("routes = %v", routes)
	}
}

func (f *ownerListFixture) safeLinkedIdentity(t *testing.T) {
	f.logs.Reset()
	eventsBefore := f.rec.count()
	f.nodes.fail = func(ctx context.Context) error { return ctx.Err() }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := serveOwnerList(f.handler, "/api/nodes"+ownerListSecretQuery, ctx, ownerListCallerID)
	f.results.fail = func(context.Context) error { return errors.New("dependency " + outcomeSentinel) }
	failed := serveOwnerList(f.handler, "/api/results"+ownerListSecretQuery, context.Background(), ownerListCallerID)
	assertGenericProblem(t, failed)
	if canceled.Body.Len() != 0 || canceled.Code == http.StatusInternalServerError {
		t.Fatalf("linked cancel = %d %q", canceled.Code, canceled.Body.String())
	}
	errtrack.FlushOutcomes(2 * time.Second)
	lines := requestLines(t, f.logs.String())
	if len(lines) != 2 {
		t.Fatalf("linked lines = %d, want the cancel and the dependency", len(lines))
	}
	assertCancellationLine(t, lines[0], "/api/nodes", ownerListCallerID)
	assertClassifiedListLine(t, lines[1], agentapi.ReasonDependency)
	if lines[1]["response_id_sha256"] != sha256Hex(ownerListCallerID) || lines[1]["request_id"] == ownerListCallerID {
		t.Fatalf("dependency link = %v", lines[1])
	}
	f.assertOnlyDependencyEvent(t, eventsBefore)
	assertNoLeak(t, f.logs.String(), ownerListCallerID)
}

func (f *ownerListFixture) assertOnlyDependencyEvent(t *testing.T, eventsBefore int) {
	t.Helper()
	if f.rec.count()-eventsBefore != 1 {
		t.Fatalf("sentry events %d, want only the dependency", f.rec.count()-eventsBefore)
	}
	serialized, err := json.Marshal(outcomeEvents(f.rec)[len(outcomeEvents(f.rec))-1])
	if err != nil || strings.Contains(string(serialized), ownerListCallerID) || strings.Contains(string(serialized), sha256Hex(ownerListCallerID)) || strings.Contains(string(serialized), outcomeSentinel) {
		t.Fatal("the dependency event carries the caller id, its digest, or the store text")
	}
}

func (f *ownerListFixture) unrelatedDetailStaysAServerError(t *testing.T) {
	f.logs.Reset()
	before, eventsBefore := serverErrorCount(t, f.tel), f.rec.count()
	f.nodes.fail = nil
	f.nodes.getErr = errors.New("detail " + outcomeSentinel)
	got := serveOwnerList(f.handler, "/api/nodes/"+nodeID+ownerListSecretQuery, context.Background(), "")
	assertGenericProblem(t, got)
	errtrack.FlushOutcomes(2 * time.Second)
	lines := outcomeLines(t, f.logs.String())
	if len(lines) != 1 || lines[0]["stage"] != unclassified || lines[0]["reason"] != unclassified ||
		f.rec.count()-eventsBefore != 1 || serverErrorCount(t, f.tel)-before != 1 {
		t.Fatalf("detail outcome = %v events %d", lines, f.rec.count()-eventsBefore)
	}
	assertNoLeak(t, f.logs.String(), "")
}

func serveOwnerList(handler http.Handler, path string, ctx context.Context, callerID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://center.test"+path, nil).WithContext(ctx)
	ownerRead(req)
	if callerID != "" {
		req.Header.Set(requestIDHeader, callerID)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func requestLines(t *testing.T, logs string) []map[string]any {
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
		if fields["msg"] == "http request" {
			lines = append(lines, fields)
		}
	}
	return lines
}

func assertCancellationLine(t *testing.T, line map[string]any, route, callerID string) {
	t.Helper()
	if line["level"] != "INFO" || line["reason"] != agentapi.ReasonCanceled || line["stage"] != agentapi.StageStore ||
		line["route"] != route || line["method"] != http.MethodGet || line["status"] != float64(0) || line["release"] != "1.2.3-test" {
		t.Fatalf("cancellation = %v", line)
	}
	if _, exported := line["error_tracking"]; exported {
		t.Fatalf("cancellation was exported: %v", line)
	}
	assertSafeListLine(t, line, callerID)
}

func assertClassifiedListLine(t *testing.T, line map[string]any, reason string) {
	t.Helper()
	if line["level"] != "ERROR" || line["reason"] != reason || line["stage"] != agentapi.StageStore ||
		line["status"] != float64(http.StatusInternalServerError) || line["error_tracking"] != errtrack.ExportQueued ||
		line["release"] != "1.2.3-test" {
		t.Fatalf("classified list = %v", line)
	}
	if route, _ := line["route"].(string); route != "/api/nodes" && route != "/api/results" {
		t.Fatalf("route = %v", line["route"])
	}
	assertSafeOutcomeLine(t, line)
}

func assertSafeListLine(t *testing.T, line map[string]any, callerID string) {
	t.Helper()
	assertSafeOutcomeLine(t, line)
	id, _ := line["request_id"].(string)
	if id == "" || id == callerID {
		t.Fatalf("request_id = %v", line["request_id"])
	}
	digest, linked := line["response_id_sha256"]
	if callerID == "" && linked {
		t.Fatalf("a generated response id was also digested: %v", line)
	}
	if callerID != "" && digest != sha256Hex(callerID) {
		t.Fatalf("response digest = %v", line["response_id_sha256"])
	}
}

func assertNoLeak(t *testing.T, logs, callerID string) {
	t.Helper()
	for _, secret := range []string{outcomeSentinel, "sibling store", "dependency ", "detail ", callerID, "token=", "remote_addr"} {
		if secret != "" && strings.Contains(logs, secret) {
			t.Fatalf("log contains %q", secret)
		}
	}
}
