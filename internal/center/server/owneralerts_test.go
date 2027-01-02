package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/alerts"
)

type fakeOwnerAlerts struct {
	err        error
	principal  string
	key        string
	input      alerts.RuleInput
	ifMatch    string
	filter     alerts.EventFilter
	page, size int
	acked      bool
	replayed   bool
	unchanged  bool
	ids        []string
	calls      []string
	summary    *alerts.Summary
}

func (f *fakeOwnerAlerts) ListRules(_ context.Context, page, size int) ([]alerts.Rule, int, error) {
	f.calls = append(f.calls, "rules")
	f.page, f.size = page, size
	return []alerts.Rule{{ID: nodeID, Name: "slow", Nodes: "all"}}, 1, f.err
}
func (f *fakeOwnerAlerts) CreateRule(_ context.Context, principal, key string, in alerts.RuleInput) (json.RawMessage, bool, error) {
	f.calls = append(f.calls, "create")
	f.principal, f.key, f.input = principal, key, in
	return json.RawMessage(`{"id":"` + nodeID + `","name":"slow"}`), false, f.err
}
func (f *fakeOwnerAlerts) GetRule(context.Context, string) (alerts.Rule, string, error) {
	f.calls = append(f.calls, "get-rule")
	return alerts.Rule{ID: nodeID, Name: "slow", Nodes: "all"}, `"rule-1"`, f.err
}
func (f *fakeOwnerAlerts) ReplaceRule(_ context.Context, id string, in alerts.RuleInput, etag string) (alerts.Rule, string, error) {
	f.calls = append(f.calls, "replace-rule")
	f.input, f.ifMatch = in, etag
	return alerts.Rule{ID: id, Name: in.Name}, `"rule-2"`, f.err
}
func (f *fakeOwnerAlerts) DeleteRule(_ context.Context, _ string, etag string) error {
	f.calls = append(f.calls, "delete-rule")
	f.ifMatch = etag
	return f.err
}
func (f *fakeOwnerAlerts) ListEvents(_ context.Context, filter alerts.EventFilter, page, size int) ([]alerts.Event, int, error) {
	f.calls = append(f.calls, "events")
	f.filter, f.page, f.size = filter, page, size
	return []alerts.Event{{ID: nodeID, NodeID: stringAddress(nodeID), Title: "slow"}}, 1, f.err
}
func (f *fakeOwnerAlerts) GetEvent(context.Context, string) (alerts.Event, string, error) {
	f.calls = append(f.calls, "get-event")
	return alerts.Event{ID: nodeID, NodeID: stringAddress(nodeID), Title: "slow"}, `"event-1"`, f.err
}
func (f *fakeOwnerAlerts) Acknowledge(_ context.Context, _ string, acked bool, etag string) (alerts.Event, string, error) {
	f.calls = append(f.calls, "ack")
	f.acked, f.ifMatch = acked, etag
	return alerts.Event{ID: nodeID, NodeID: stringAddress(nodeID), Acked: acked}, `"event-2"`, f.err
}

func stringAddress(value string) *string { return &value }

func (f *fakeOwnerAlerts) AcknowledgeAll(context.Context) (string, error) {
	f.calls = append(f.calls, "ack-all")
	return commandID, f.err
}

func (f *fakeOwnerAlerts) Summary(context.Context) (alerts.Summary, error) {
	f.calls = append(f.calls, "summary")
	if f.err != nil {
		return alerts.Summary{}, f.err
	}
	if f.summary != nil {
		return *f.summary, nil
	}
	return defaultOwnerAlertSummary(), nil
}

func defaultOwnerAlertSummary() alerts.Summary {
	id := nodeID
	return alerts.Summary{
		Events:     []alerts.Event{{ID: nodeID, NodeID: &id, Severity: "warn", TS: "2026-01-02T03:04:05Z", Title: "slow", Detail: ""}},
		OpenCount:  1,
		BadgeCount: 1,
	}
}

func (f *fakeOwnerAlerts) PreviewAcknowledge(_ context.Context, filter alerts.EventFilter) (alerts.AckPreview, error) {
	f.calls = append(f.calls, "ack-preview")
	f.filter = filter
	return alerts.AckPreview{Total: 1, IDs: []string{nodeID}, AsOf: "2026-01-02T03:04:05Z"}, f.err
}

func (f *fakeOwnerAlerts) AcknowledgeSelected(_ context.Context, principal, key string, filter alerts.EventFilter, ids []string) (string, int, bool, error) {
	f.calls = append(f.calls, "ack-selected")
	f.principal, f.key, f.filter, f.ids = principal, key, filter, ids
	affected := len(ids)
	if f.unchanged {
		affected = 0
	}
	return commandID, affected, f.replayed, f.err
}

var (
	_ OwnerAlertsSelectiveAck = (*fakeOwnerAlerts)(nil)
	_ OwnerAlertsSelectiveAck = (*alerts.Store)(nil)
	_ OwnerAlertsSummary      = (*fakeOwnerAlerts)(nil)
	_ OwnerAlertsSummary      = (*alerts.Store)(nil)
)

// The legacy acknowledge-everything collection and its dedicated selective acknowledgement actions.
const (
	alertAckLegacyPath    = "/api/alerts/acknowledgements"
	alertAckPreviewPath   = alertAckLegacyPath + "/preview"
	alertAckSelectionPath = alertAckLegacyPath + "/selection"
	alertAckReplayKey     = "ack-selected-1"
	ackPreviewOnlyJSON    = `{"preview":true}`
)

var (
	ackIDsJSON   = `{"ids":["` + nodeID + `"]}`
	ackMixedJSON = `{"preview":true,"ids":["` + nodeID + `"]}`
)

const alertRuleJSON = `{"name":"Slow download","metric":"down_pct","op":"<","value":80,"forTests":3,"nodes":"all","severity":"warn","channels":["email"],"enabled":true}`

func alertsHandlerFor(store OwnerAlertsStore) http.Handler {
	return newNodeHandler(Options{OwnerAlerts: store})
}

func TestOwnerAlertsAuthenticationAndRoutes(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	for _, path := range []string{"/api/alerts/rules", "/api/alerts/rules/" + nodeID, "/api/alerts/events", "/api/alerts/events/" + nodeID, "/api/alerts/summary"} {
		if rec := do(h, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without session = %d", path, rec.Code)
		}
		if rec := do(h, http.MethodGet, path, "", ownerRead); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d (%s)", path, rec.Code, rec.Body.String())
		}
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/alerts/rules", alertRuleJSON},
		{http.MethodPut, "/api/alerts/rules/" + nodeID, alertRuleJSON},
		{http.MethodDelete, "/api/alerts/rules/" + nodeID, ""},
		{http.MethodPut, "/api/alerts/events/" + nodeID + "/ack", `{"acked":true}`},
	} {
		rec := do(h, tc.method, tc.path, tc.body, ownerRead)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s %s without write authorization = %d", tc.method, tc.path, rec.Code)
		}
	}
	if !ownerAlertsRoute("/api/alerts/rules") || !ownerAlertsRoute("/api/alerts/events/"+nodeID+"/ack") || ownerAlertsRoute("/api/alerts/settings") {
		t.Fatal("alert route detection does not match supported resources")
	}
}

func TestOwnerAlertRuleCRUD(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	list := do(h, http.MethodGet, "/api/alerts/rules?page=2&size=10", "", ownerRead)
	if list.Code != http.StatusOK || store.page != 2 || store.size != 10 || !strings.Contains(list.Body.String(), `"pagination"`) {
		t.Fatalf("rules list = %d %s", list.Code, list.Body.String())
	}

	create := do(h, http.MethodPost, "/api/alerts/rules", alertRuleJSON, ownerWriteWith(map[string]string{"Idempotency-Key": "alert-create-1"}))
	if create.Code != http.StatusCreated || store.principal != "owner-id" || store.key != "alert-create-1" ||
		create.Header().Get("Location") != "/api/alerts/rules/"+nodeID || !strings.Contains(create.Body.String(), `"id":"`+nodeID+`"`) {
		t.Fatalf("rule create = %d %s headers=%v", create.Code, create.Body.String(), create.Header())
	}
	if store.input.Name != "Slow download" || !store.input.AllNodes {
		t.Fatalf("create input = %+v", store.input)
	}

	path := "/api/alerts/rules/" + nodeID
	if rec := do(h, http.MethodGet, path, "", ownerRead); rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"rule-1"` {
		t.Fatalf("rule get = %d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	replaced := do(h, http.MethodPut, path, alertRuleJSON, ownerWriteWith(map[string]string{"If-Match": `"old"`}))
	if replaced.Code != http.StatusOK || store.ifMatch != `"old"` || replaced.Header().Get("ETag") != `"rule-2"` {
		t.Fatalf("rule replace = %d %s", replaced.Code, replaced.Body.String())
	}
	if rec := do(h, http.MethodPut, path, alertRuleJSON, ownerWriteWith(nil)); rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("rule replace without ETag = %d", rec.Code)
	}
	if rec := do(h, http.MethodDelete, path, "", ownerWriteWith(map[string]string{"If-Match": `"old"`})); rec.Code != http.StatusNoContent || store.ifMatch != `"old"` {
		t.Fatalf("rule delete = %d %s", rec.Code, rec.Body.String())
	}
	store.err = alerts.ErrStale
	if rec := do(h, http.MethodPut, path, alertRuleJSON, ownerWriteWith(map[string]string{"If-Match": `"old"`})); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale replace = %d", rec.Code)
	}
}

func TestOwnerAlertRuleValidationAndMethods(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	for _, body := range []string{
		`{"metric":"ping"}`,
		strings.Replace(alertRuleJSON, `"nodes":"all"`, `"nodes":null`, 1),
		strings.Replace(alertRuleJSON, `"metric":"down_pct"`, `"metric":"unknown"`, 1),
		strings.Replace(alertRuleJSON, `"channels":["email"]`, `"channels":[]`, 1),
	} {
		if rec := do(h, http.MethodPost, "/api/alerts/rules", body, ownerWriteWith(map[string]string{"Idempotency-Key": "key"})); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("invalid rule %s = %d", body, rec.Code)
		}
	}
	if rec := do(h, http.MethodPost, "/api/alerts/rules", alertRuleJSON, ownerWriteWith(nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("create without idempotency key = %d", rec.Code)
	}
	if rec := do(h, http.MethodPatch, "/api/alerts/rules/"+nodeID, alertRuleJSON, ownerWriteWith(nil)); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unsupported method = %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/api/alerts/rules/bad", "", ownerRead); rec.Code != http.StatusNotFound {
		t.Fatalf("invalid resource id = %d", rec.Code)
	}
	store.err = alerts.ErrInvalid
	if rec := do(h, http.MethodPost, "/api/alerts/rules", alertRuleJSON, ownerWriteWith(map[string]string{"Idempotency-Key": "key"})); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("store validation = %d", rec.Code)
	}
	store.err = errors.New("private db error")
	if rec := do(h, http.MethodGet, "/api/alerts/rules", "", ownerRead); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "private db error") {
		t.Fatalf("internal error exposed = %d %s", rec.Code, rec.Body.String())
	}
}

func TestOwnerAlertSummaryEnvelope(t *testing.T) {
	node := nodeID
	resolved := "2026-01-02T04:00:00Z"
	store := &fakeOwnerAlerts{summary: &alerts.Summary{
		Events: []alerts.Event{{
			ID: nodeID, RuleID: &node, NodeID: &node, ISPID: &node, Severity: "info",
			TS: "2026-01-02T03:04:05.123456Z", ResolvedAt: &resolved, Title: "note", Detail: "older than the display range",
		}},
		OpenCount: 9, BadgeCount: 3,
	}}
	h := alertsHandlerFor(store)
	rec := do(h, http.MethodGet, "/api/alerts/summary?state=open&from=2020-01-01T00:00:00Z", "", ownerRead)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("summary = %d cache=%q %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	assertOwnerAlertSummaryBody(t, rec.Body.Bytes())
	if strings.Join(store.calls, ",") != "summary" {
		t.Fatalf("calls = %v", store.calls)
	}
	assertOwnerAlertSummaryNilEvents(t, h, store)
}

func assertOwnerAlertSummaryBody(t *testing.T, raw []byte) {
	t.Helper()
	var body struct {
		Success bool           `json:"success"`
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    alerts.Summary `json:"data"`
		Meta    map[string]any `json:"meta"`
		Errors  any            `json:"errors"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if !body.Success || body.Code != http.StatusOK || body.Message != "Success" || body.Errors != nil || len(body.Meta) != 0 {
		t.Fatalf("envelope = %+v", body)
	}
	assertOwnerAlertSummaryData(t, body.Data)
}

func assertOwnerAlertSummaryData(t *testing.T, data alerts.Summary) {
	t.Helper()
	if data.OpenCount != 9 || data.BadgeCount != 3 || len(data.Events) != 1 || data.Events[0].ID != nodeID || data.Events[0].Severity != "info" {
		t.Fatalf("counts were recomputed from the page: %+v", data)
	}
}

func assertOwnerAlertSummaryNilEvents(t *testing.T, h http.Handler, store *fakeOwnerAlerts) {
	t.Helper()
	store.summary = &alerts.Summary{OpenCount: 2, BadgeCount: 1}
	empty := do(h, http.MethodGet, "/api/alerts/summary", "", ownerRead)
	if empty.Code != http.StatusOK || !strings.Contains(empty.Body.String(), `"events":[]`) || !strings.Contains(empty.Body.String(), `"openCount":2`) || !strings.Contains(empty.Body.String(), `"badgeCount":1`) {
		t.Fatalf("nil events = %d %s", empty.Code, empty.Body.String())
	}
}

func TestOwnerAlertSummaryAuthAndRateLimit(t *testing.T) {
	store := &fakeOwnerAlerts{}
	assertOwnerAlertSummaryRouteAuth(t, alertsHandlerFor(store))
	assertOwnerAlertSummaryRateLimit(t, store)
}

func assertOwnerAlertSummaryRouteAuth(t *testing.T, full http.Handler) {
	t.Helper()
	if rec := do(full, http.MethodGet, "/api/alerts/summary", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET without session = %d", rec.Code)
	}
	if rec := do(full, http.MethodPost, "/api/alerts/summary", "", ownerWriteWith(nil)); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("POST = %d allow=%q body=%s", rec.Code, rec.Header().Get("Allow"), rec.Body.String())
	}
	if !ownerAlertsRoute("/api/alerts/summary") || ownerAlertsRoute("/api/alerts/summary/"+nodeID) || ownerAlertsRoute("/api/alerts/settings") {
		t.Fatal("summary route detection")
	}
}

func assertOwnerAlertSummaryRateLimit(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	limited := &ownerAlerts{store: store, limiter: newNodeRateLimiter(60, 1)}
	serve := http.HandlerFunc(limited.serve)
	asOwner := func(r *http.Request) {
		*r = *r.WithContext(context.WithValue(r.Context(), ownerIdentityContextKey{}, "owner-id"))
	}
	store.calls = nil
	if rec := do(serve, http.MethodGet, "/api/alerts/summary", "", nil); rec.Code != http.StatusUnauthorized || len(store.calls) != 0 {
		t.Fatalf("direct unauthenticated = %d calls=%v", rec.Code, store.calls)
	}
	if rec := do(serve, http.MethodGet, "/api/alerts/summary", "", asOwner); rec.Code != http.StatusOK {
		t.Fatalf("first summary = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(serve, http.MethodGet, "/api/alerts/summary", "", asOwner); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limited = %d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if strings.Join(store.calls, ",") != "summary" {
		t.Fatalf("calls = %v", store.calls)
	}
}

func TestOwnerAlertEventsFiltersAndAcknowledgement(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	list := do(h, http.MethodGet, "/api/alerts/events?state=all&severity=crit&node="+nodeID+"&page=3&size=7", "", ownerRead)
	if list.Code != http.StatusOK || store.filter != (alerts.EventFilter{State: "all", Severity: "crit", NodeID: nodeID}) || store.page != 3 || store.size != 7 {
		t.Fatalf("events filter = %+v page=%d size=%d response=%d %s", store.filter, store.page, store.size, list.Code, list.Body.String())
	}
	if rec := do(h, http.MethodGet, "/api/alerts/events?state=bad", "", ownerRead); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid event state = %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/api/alerts/events?severity=urgent", "", ownerRead); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid severity = %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/api/alerts/events?node=bad", "", ownerRead); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid node filter = %d", rec.Code)
	}
	eventPath := "/api/alerts/events/" + nodeID
	if rec := do(h, http.MethodGet, eventPath, "", ownerRead); rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"event-1"` {
		t.Fatalf("event detail = %d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
	ackPath := eventPath + "/ack"
	if rec := do(h, http.MethodPut, ackPath, `{"acked":false}`, ownerWriteWith(map[string]string{"If-Match": `"event-1"`})); rec.Code != http.StatusOK || store.acked || store.ifMatch != `"event-1"` || rec.Header().Get("ETag") != `"event-2"` {
		t.Fatalf("event reopen = %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{"{}", http.StatusUnprocessableEntity},
		{`{"acked":true,"extra":true}`, http.StatusBadRequest},
	} {
		if rec := do(h, http.MethodPut, ackPath, tc.body, ownerWriteWith(map[string]string{"If-Match": `"event-1"`})); rec.Code != tc.want {
			t.Errorf("invalid acknowledgement %s = %d, want %d", tc.body, rec.Code, tc.want)
		}
	}
	store.err = alerts.ErrNotFound
	if rec := do(h, http.MethodGet, eventPath, "", ownerRead); rec.Code != http.StatusNotFound {
		t.Fatalf("missing event = %d", rec.Code)
	}
}

func TestOwnerAlertsAcknowledgeAll(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	if rec := do(h, http.MethodPost, "/api/alerts/acknowledgements", "", nil); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("without credentials = %d", rec.Code)
	}
	if rec := do(h, http.MethodPost, "/api/alerts/acknowledgements", "", ownerWriteWith(nil)); rec.Code != http.StatusUnprocessableEntity && rec.Code != http.StatusBadRequest {
		t.Fatalf("without an Idempotency-Key = %d", rec.Code)
	}
	rec := do(h, http.MethodPost, "/api/alerts/acknowledgements", "", ownerWriteWith(map[string]string{"Idempotency-Key": "ack-all-1"}))
	if rec.Code != http.StatusAccepted || rec.Header().Get("Location") != "/api/jobs/"+commandID || !strings.Contains(rec.Body.String(), `"status":"succeeded"`) {
		t.Fatalf("ack all = %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if rec := do(h, http.MethodGet, "/api/alerts/acknowledgements", "", ownerRead); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	store.err = errors.New("db down")
	rec = do(h, http.MethodPost, "/api/alerts/acknowledgements", "", ownerWriteWith(map[string]string{"Idempotency-Key": "ack-all-2"}))
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("store failure = %d %s", rec.Code, rec.Body.String())
	}
}

func TestOwnerAlertStorageFailuresAcrossEndpoints(t *testing.T) {
	h := alertsHandlerFor(&fakeOwnerAlerts{err: errors.New("private database detail")})
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/alerts/rules", ""}, {"GET", "/api/alerts/rules/" + nodeID, ""},
		{"PUT", "/api/alerts/rules/" + nodeID, alertRuleJSON}, {"DELETE", "/api/alerts/rules/" + nodeID, ""},
		{"POST", "/api/alerts/rules", alertRuleJSON}, {"GET", "/api/alerts/events", ""},
		{"GET", "/api/alerts/events/" + nodeID, ""}, {"PUT", "/api/alerts/events/" + nodeID + "/ack", `{"acked":true}`},
		{"GET", "/api/alerts/summary", ""},
		{"POST", "/api/alerts/acknowledgements", ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			rec := do(h, tc.method, tc.path, tc.body, func(r *http.Request) {
				ownerWrite(r)
				r.Header.Set("If-Match", `"current"`)
				r.Header.Set("Idempotency-Key", "failure-key")
			})
			if rec.Code != 500 || strings.Contains(rec.Body.String(), "private database detail") {
				t.Fatalf("response %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAlertInvalidMethodsAndRequestBodies(t *testing.T) {
	h := alertsHandlerFor(&fakeOwnerAlerts{})
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/api/alerts/events", "", 405}, {"POST", "/api/alerts/events/" + nodeID, "", 405},
		{"GET", "/api/alerts/events/" + nodeID + "/ack", "", 405}, {"GET", "/api/alerts/events/invalid/ack", "", 404},
		{"GET", "/api/alerts/events/invalid", "", 404}, {"GET", "/api/alerts/rules/invalid", "", 404},
		{"POST", "/api/alerts/rules", `null`, 400}, {"POST", "/api/alerts/rules", `[]`, 400},
		{"POST", "/api/alerts/rules", `{"name":false}`, 400},
		{"POST", "/api/alerts/rules", strings.Replace(alertRuleJSON, `"nodes":"all"`, `"nodes":null`, 1), 422},
		{"POST", "/api/alerts/rules", strings.Replace(alertRuleJSON, `"nodes":"all"`, `"nodes":["invalid"]`, 1), 422},
	} {
		rec := do(h, tc.method, tc.path, tc.body, func(r *http.Request) { ownerWrite(r); r.Header.Set("Idempotency-Key", "invalid-input") })
		if rec.Code != tc.want {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestRuleEngineAndEventThresholdValidation(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	replace := func(engine string, value int) int {
		body := fmt.Sprintf(`{"name":"Address","metric":"ip_changed","op":"=","value":%d,"forTests":1,"nodes":"all","severity":"info","channels":["email"],"enabled":true,"engine":%s}`, value, engine)
		return do(h, http.MethodPut, "/api/alerts/rules/"+nodeID, body, ownerWriteWith(map[string]string{"If-Match": `"old"`})).Code
	}
	if status := replace(`"librespeed"`, 1); status != http.StatusOK || store.input.Engine != "librespeed" {
		t.Errorf("explicit engine status %d, stored engine %q", status, store.input.Engine)
	}
	for _, engine := range []string{`"other"`, `""`, "null"} {
		if status := replace(engine, 1); status != http.StatusUnprocessableEntity {
			t.Errorf("invalid engine %s returned %d", engine, status)
		}
	}
	if status := replace(`"ookla"`, 50); status != http.StatusUnprocessableEntity {
		t.Errorf("invalid event threshold returned %d", status)
	}
}

// AC3: PUT without engine keeps the stored pin, an explicit engine changes it, and POST is unchanged.
func TestAC3OwnerRuleReplaceWithoutEngineKeepsPin(t *testing.T) {
	store := &fakeOwnerAlerts{}
	h := alertsHandlerFor(store)
	path := "/api/alerts/rules/" + nodeID
	if rec := do(h, http.MethodPut, path, alertRuleJSON, ownerWriteWith(map[string]string{"If-Match": `"rule-1"`})); rec.Code != http.StatusOK || !store.input.KeepEngine || store.input.Engine != "" {
		t.Fatalf("omitted engine = %d keep=%t engine=%q", rec.Code, store.input.KeepEngine, store.input.Engine)
	}
	pinned := strings.TrimSuffix(alertRuleJSON, "}") + `,"engine":"ookla"}`
	if rec := do(h, http.MethodPut, path, pinned, ownerWriteWith(map[string]string{"If-Match": `"rule-1"`})); rec.Code != http.StatusOK || store.input.KeepEngine || store.input.Engine != "ookla" {
		t.Fatalf("explicit engine = %d keep=%t engine=%q", rec.Code, store.input.KeepEngine, store.input.Engine)
	}
	if rec := do(h, http.MethodPost, "/api/alerts/rules", alertRuleJSON, ownerWriteWith(map[string]string{"Idempotency-Key": "alert-create-ac3"})); rec.Code != http.StatusCreated || store.input.KeepEngine {
		t.Fatalf("create = %d keep=%t", rec.Code, store.input.KeepEngine)
	}
}

// Ongoing and unacked are independent, the historical open default is kept and asOf bounds stable pages.
func TestOwnerAlertEventsIndependentStateFilters(t *testing.T) {
	store := &fakeOwnerAlerts{}
	assertOwnerAlertEventStateFilters(t, store)
	assertOwnerAlertEventBoundedPage(t, store)
	assertOwnerAlertEventCursorPage(t, store)
	assertOwnerAlertEventInvalidFilters(t, store)
}

func assertOwnerAlertEventStateFilters(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	for _, tc := range []struct {
		query string
		want  alerts.EventFilter
	}{
		{"", alerts.EventFilter{State: "open"}},
		{"?state=all", alerts.EventFilter{State: "all"}},
		{"?ongoing=true", alerts.EventFilter{State: "all", Ongoing: "true"}},
		{"?state=open&ongoing=true", alerts.EventFilter{State: "open", Ongoing: "true"}},
		{"?ongoing=true&unacked=true", alerts.EventFilter{State: "all", Ongoing: "true", Unacked: "true"}},
		{"?ongoing=true&unacked=false", alerts.EventFilter{State: "all", Ongoing: "true", Unacked: "false"}},
		{"?ongoing=false&unacked=true", alerts.EventFilter{State: "all", Ongoing: "false", Unacked: "true"}},
		{"?ongoing=false&unacked=false", alerts.EventFilter{State: "all", Ongoing: "false", Unacked: "false"}},
	} {
		rec := do(alertsHandlerFor(store), http.MethodGet, "/api/alerts/events"+tc.query, "", ownerRead)
		if rec.Code != http.StatusOK || store.filter != tc.want {
			t.Errorf("events%s = %d filter=%+v, want %+v", tc.query, rec.Code, store.filter, tc.want)
		}
	}
}

func assertOwnerAlertEventBoundedPage(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	rec := do(alertsHandlerFor(store), http.MethodGet, "/api/alerts/events?unacked=true&asOf=2026-01-02T03:04:05Z&page=2&size=25", "", ownerRead)
	if rec.Code != http.StatusOK || !store.filter.AsOf.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) || store.page != 2 || store.size != 25 {
		t.Fatalf("bounded page = %d filter=%+v page=%d size=%d", rec.Code, store.filter, store.page, store.size)
	}
}

// A cursor continues after the last event shown; no browser clock value is implied.
func assertOwnerAlertEventCursorPage(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	rec := do(alertsHandlerFor(store), http.MethodGet, "/api/alerts/events?unacked=true&cursorTs=2026-01-02T03:04:05.123456Z&cursorId="+strings.ToUpper(nodeID)+"&page=2&size=25", "", ownerRead)
	if rec.Code != http.StatusOK || !store.filter.CursorTS.Equal(time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)) || store.filter.CursorID != strings.ToLower(nodeID) ||
		!store.filter.AsOf.IsZero() || store.page != 2 {
		t.Fatalf("cursor page = %d filter=%+v page=%d", rec.Code, store.filter, store.page)
	}
}

func assertOwnerAlertEventInvalidFilters(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	for _, query := range []string{"?ongoing=yes", "?unacked=1", "?state=open&unacked=false", "?asOf=yesterday", "?cursorTs=2026-01-02T03:04:05Z",
		"?cursorId=" + nodeID, "?cursorTs=yesterday&cursorId=" + nodeID, "?cursorTs=2026-01-02T03:04:05Z&cursorId=bad"} {
		if rec := do(alertsHandlerFor(store), http.MethodGet, "/api/alerts/events"+query, "", ownerRead); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("invalid filter %s = %d", query, rec.Code)
		}
	}
}

// Preview shows the unacknowledged matching scope; only a keyed owner confirmation of valid IDs reaches the write.
func TestOwnerAlertsSelectiveAcknowledgement(t *testing.T) {
	store := &fakeOwnerAlerts{}
	assertSelectiveAckPreview(t, store)
	confirm := `{"ids":["` + nodeID + `"],"ongoing":true,"severity":"crit","asOf":"2026-01-02T03:04:05Z"}`
	assertSelectiveAckConfirm(t, store, confirm)
	assertSelectiveAckOutcomes(t, store, confirm)
	assertSelectiveAckMethods(t, store)
	key := ownerWriteWith(map[string]string{"Idempotency-Key": "ack-selected-2"})
	for _, cases := range [][]selectiveAckCase{
		previewAckRejectionCases(key),
		selectiveAckRejectionCases(confirm, key),
		legacyAckRejectionCases(confirm, key),
		wrongAckEndpointCases(confirm, key),
	} {
		assertSelectiveAckRejections(t, store, cases)
	}
	assertSelectiveAckFailureAndLegacy(t, store, confirm, key)
}

type selectiveAckCase struct {
	name, path, body string
	auth             func(*http.Request)
}

// assertSelectiveAckPreview checks the owner-only preview needs no Idempotency-Key and only reads the scope.
func assertSelectiveAckPreview(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	preview := do(alertsHandlerFor(store), http.MethodPost, "/api/alerts/acknowledgements/preview", `{"preview":true,"ongoing":true,"severity":"crit"}`, ownerWriteWith(nil))
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), `"ids":["`+nodeID+`"]`) ||
		store.filter != (alerts.EventFilter{State: "all", Severity: "crit", Ongoing: "true", Unacked: "true"}) {
		t.Fatalf("preview = %d %s filter=%+v", preview.Code, preview.Body.String(), store.filter)
	}
	if strings.Join(store.calls, ",") != "ack-preview" || store.key != "" || store.principal != "" {
		t.Fatalf("preview must only read: calls=%v key=%q principal=%q", store.calls, store.key, store.principal)
	}
}

// assertSelectiveAckConfirm checks the keyed selection propagates the principal, key, filter and confirmed IDs.
func assertSelectiveAckConfirm(t *testing.T, store *fakeOwnerAlerts, confirm string) {
	t.Helper()
	rec := do(alertsHandlerFor(store), http.MethodPost, "/api/alerts/acknowledgements/selection", confirm, ownerWriteWith(map[string]string{"Idempotency-Key": alertAckReplayKey}))
	if !selectiveAckJobAccepted(rec.Code, rec.Header().Get("Location"), rec.Body.String()) || !selectiveAckScopedToNode(store) {
		t.Fatalf("confirm = %d %s filter=%+v ids=%v", rec.Code, rec.Body.String(), store.filter, store.ids)
	}
	if strings.Join(store.calls, ",") != "ack-preview,ack-selected" || store.principal == "" || store.key != alertAckReplayKey {
		t.Fatalf("calls = %v principal=%q key=%q", store.calls, store.principal, store.key)
	}
}

// selectiveAckJobAccepted reports whether a confirmation was accepted as the command job with one acknowledgement.
func selectiveAckJobAccepted(code int, location, body string) bool {
	return code == http.StatusAccepted && location == "/api/jobs/"+commandID && strings.Contains(body, `"acknowledged":1`)
}

// selectiveAckScopedToNode reports whether the store received only the node within a pinned unacknowledged scope.
func selectiveAckScopedToNode(store *fakeOwnerAlerts) bool {
	return len(store.ids) == 1 && store.ids[0] == nodeID && store.filter.Unacked == "true" && !store.filter.AsOf.IsZero()
}

// assertSelectiveAckOutcomes covers a keyed replay, a confirmation that changed nothing and a key reused with another payload.
func assertSelectiveAckOutcomes(t *testing.T, store *fakeOwnerAlerts, confirm string) {
	t.Helper()
	key := ownerWriteWith(map[string]string{"Idempotency-Key": alertAckReplayKey})
	store.replayed = true
	rec := do(alertsHandlerFor(store), http.MethodPost, alertAckSelectionPath, confirm, key)
	if rec.Code != http.StatusAccepted || rec.Header().Get("Location") != "/api/jobs/"+commandID || store.key != alertAckReplayKey {
		t.Fatalf("replay = %d %v key=%q", rec.Code, rec.Header(), store.key)
	}
	store.replayed, store.unchanged = false, true
	rec = do(alertsHandlerFor(store), http.MethodPost, alertAckSelectionPath, confirm, key)
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"acknowledged":0`) || !strings.Contains(rec.Body.String(), `"requested":1`) {
		t.Fatalf("no affected rows = %d %s", rec.Code, rec.Body.String())
	}
	store.unchanged, store.err = false, alerts.ErrConflict
	rec = do(alertsHandlerFor(store), http.MethodPost, alertAckSelectionPath, ackIDsJSON, key)
	if rec.Code != http.StatusConflict {
		t.Fatalf("payload conflict = %d %s", rec.Code, rec.Body.String())
	}
	store.err = nil
}

// assertSelectiveAckMethods checks the dedicated actions accept only POST.
func assertSelectiveAckMethods(t *testing.T, store *fakeOwnerAlerts) {
	t.Helper()
	store.calls = nil
	for _, path := range []string{alertAckPreviewPath, alertAckSelectionPath} {
		if rec := do(alertsHandlerFor(store), http.MethodGet, path, "", ownerRead); rec.Code != http.StatusMethodNotAllowed || len(store.calls) != 0 {
			t.Errorf("GET %s = %d calls=%v", path, rec.Code, store.calls)
		}
	}
}

func previewAckRejectionCases(key func(*http.Request)) []selectiveAckCase {
	return []selectiveAckCase{
		{"anonymous preview", alertAckPreviewPath, ackPreviewOnlyJSON, nil},
		{"viewer preview", alertAckPreviewPath, ackPreviewOnlyJSON, ownerRead},
		{"preview empty body", alertAckPreviewPath, "", key},
		{"preview without flag", alertAckPreviewPath, `{}`, key},
		{"not a preview", alertAckPreviewPath, `{"preview":false}`, key},
		{"preview with ids", alertAckPreviewPath, ackMixedJSON, key},
		{"preview unknown field", alertAckPreviewPath, `{"preview":true,"acked":true}`, key},
		{"preview invalid filter", alertAckPreviewPath, `{"preview":true,"severity":"urgent"}`, key},
		{"preview null body", alertAckPreviewPath, `null`, key},
	}
}

func selectiveAckRejectionCases(confirm string, key func(*http.Request)) []selectiveAckCase {
	cancelled := func(r *http.Request) {
		ownerWrite(r)
		r.Header.Set("Idempotency-Key", "ack-cancelled")
		ctx, cancel := context.WithCancel(r.Context())
		cancel()
		*r = *r.WithContext(ctx)
	}
	return []selectiveAckCase{
		{"anonymous", alertAckSelectionPath, confirm, nil},
		{"viewer", alertAckSelectionPath, confirm, ownerRead},
		{"no idempotency key", alertAckSelectionPath, confirm, ownerWriteWith(nil)},
		{"filter without ids", alertAckSelectionPath, `{"ongoing":true}`, key},
		{"selection as preview", alertAckSelectionPath, ackMixedJSON, key},
		{"invalid id", alertAckSelectionPath, `{"ids":["bad"]}`, key},
		{"duplicate ids", alertAckSelectionPath, `{"ids":["` + nodeID + `","` + nodeID + `"]}`, key},
		{"unknown field", alertAckSelectionPath, `{"ids":["` + nodeID + `"],"acked":true}`, key},
		{"invalid filter", alertAckSelectionPath, `{"ids":["` + nodeID + `"],"severity":"urgent"}`, key},
		{"empty body", alertAckSelectionPath, "", key},
		{"empty object", alertAckSelectionPath, `{}`, key},
		{"null body", alertAckSelectionPath, `null`, key},
		{"padded null body", alertAckSelectionPath, " null\n", key},
		{"empty ids confirmation", alertAckSelectionPath, `{"ids":[]}`, key},
		{"null ids confirmation", alertAckSelectionPath, `{"ids":null}`, key},
		{"cancelled", alertAckSelectionPath, confirm, cancelled},
	}
}

// legacyAckRejectionCases ensures the acknowledge-everything route refuses any scoped, mixed or unknown body.
func legacyAckRejectionCases(confirm string, key func(*http.Request)) []selectiveAckCase {
	return []selectiveAckCase{
		{"legacy preview", alertAckLegacyPath, ackPreviewOnlyJSON, key},
		{"legacy ids", alertAckLegacyPath, ackIDsJSON, key},
		{"legacy selection", alertAckLegacyPath, confirm, key},
		{"legacy mixed", alertAckLegacyPath, ackMixedJSON, key},
		{"legacy unknown field", alertAckLegacyPath, `{"acked":true}`, key},
		{"legacy null body", alertAckLegacyPath, `null`, key},
		{"legacy array body", alertAckLegacyPath, `[]`, key},
		{"legacy invalid json", alertAckLegacyPath, `{`, key},
	}
}

func wrongAckEndpointCases(confirm string, key func(*http.Request)) []selectiveAckCase {
	return []selectiveAckCase{
		{"preview subpath", alertAckPreviewPath + "/" + nodeID, ackPreviewOnlyJSON, key},
		{"selection subpath", alertAckSelectionPath + "/" + nodeID, confirm, key},
		{"nested selection subpath", alertAckSelectionPath + "/" + nodeID + "/ack", confirm, key},
		{"unknown action", alertAckLegacyPath + "/previews", ackPreviewOnlyJSON, key},
		{"id as action", alertAckLegacyPath + "/" + nodeID, confirm, key},
		{"selection under events", "/api/alerts/events/selection", confirm, key},
	}
}

func assertSelectiveAckRejections(t *testing.T, store *fakeOwnerAlerts, cases []selectiveAckCase) {
	t.Helper()
	for _, tc := range cases {
		store.calls = nil
		if rec := do(alertsHandlerFor(store), http.MethodPost, tc.path, tc.body, tc.auth); rec.Code < 400 || len(store.calls) != 0 {
			t.Errorf("%s %s = %d calls=%v", tc.name, tc.path, rec.Code, store.calls)
		}
	}
}

func assertSelectiveAckFailureAndLegacy(t *testing.T, store *fakeOwnerAlerts, confirm string, key func(*http.Request)) {
	t.Helper()
	store.err = errors.New("private db error")
	for _, tc := range []selectiveAckCase{{"preview", alertAckPreviewPath, ackPreviewOnlyJSON, key}, {"selection", alertAckSelectionPath, confirm, key}} {
		if rec := do(alertsHandlerFor(store), http.MethodPost, tc.path, tc.body, tc.auth); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "private db error") {
			t.Fatalf("%s store failure = %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	store.err = nil
	for _, body := range []string{"", `{}`, " {}\n"} {
		store.calls = nil
		if rec := do(alertsHandlerFor(store), http.MethodPost, alertAckLegacyPath, body, ownerWriteWith(map[string]string{"Idempotency-Key": "ack-all-legacy"})); rec.Code != http.StatusAccepted || strings.Join(store.calls, ",") != "ack-all" {
			t.Fatalf("legacy acknowledge all %q = %d calls=%v", body, rec.Code, store.calls)
		}
	}
}

// Missing selective support and oversized acknowledgement bodies return safe API problems without store writes.
func TestOwnerAlertsAcknowledgementProblems(t *testing.T) {
	store := &fakeOwnerAlerts{}
	path := alertAckLegacyPath
	key := ownerWriteWith(map[string]string{"Idempotency-Key": "ack-problem-1"})
	basic := alertsHandlerFor(struct{ OwnerAlertsStore }{store})
	for _, tc := range []selectiveAckCase{{"preview", alertAckPreviewPath, ackPreviewOnlyJSON, key}, {"selection", alertAckSelectionPath, ackIDsJSON, key}} {
		if rec := do(basic, http.MethodPost, tc.path, tc.body, tc.auth); rec.Code != http.StatusInternalServerError ||
			!strings.Contains(rec.Body.String(), "Internal failure; safe detail only.") || len(store.calls) != 0 {
			t.Fatalf("missing selective support for %s = %d %s calls=%v", tc.name, rec.Code, rec.Body.String(), store.calls)
		}
	}
	oversized := "{}" + strings.Repeat(" ", int(maxNodeRequestBody))
	if rec := do(alertsHandlerFor(store), http.MethodPost, path, oversized, key); rec.Code != http.StatusRequestEntityTooLarge ||
		!strings.Contains(rec.Body.String(), "The request body exceeds the allowed size.") || len(store.calls) != 0 {
		t.Fatalf("oversized body = %d calls=%v", rec.Code, store.calls)
	}
}
