package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jooservices/speedtest/internal/center/alerts"
)

// OwnerAlertsStore is the session-protected API for rule configuration and alert activity.
type OwnerAlertsStore interface {
	ListRules(context.Context, int, int) ([]alerts.Rule, int, error)
	CreateRule(context.Context, string, string, alerts.RuleInput) (json.RawMessage, bool, error)
	GetRule(context.Context, string) (alerts.Rule, string, error)
	ReplaceRule(context.Context, string, alerts.RuleInput, string) (alerts.Rule, string, error)
	DeleteRule(context.Context, string, string) error
	ListEvents(context.Context, alerts.EventFilter, int, int) ([]alerts.Event, int, error)
	GetEvent(context.Context, string) (alerts.Event, string, error)
	Acknowledge(context.Context, string, bool, string) (alerts.Event, string, error)
	AcknowledgeAll(context.Context) (string, error)
}

// OwnerAlertsSelectiveAck is optionally implemented by an OwnerAlertsStore to preview and confirm acknowledging a
// filtered scope. It is separate so existing OwnerAlertsStore implementations keep compiling unchanged.
type OwnerAlertsSelectiveAck interface {
	PreviewAcknowledge(context.Context, alerts.EventFilter) (alerts.AckPreview, error)
	AcknowledgeSelected(context.Context, alerts.EventFilter, []string) (string, int, error)
}

type ownerAlerts struct {
	store   OwnerAlertsStore
	limiter *nodeRateLimiter
}

func newOwnerAlertsHandler(store OwnerAlertsStore, auth *serverAuth) http.Handler {
	h := &ownerAlerts{store: store, limiter: newOwnerRateLimiter()}
	read := auth.requireSession(http.HandlerFunc(h.serve))
	write := auth.requireOwner(http.HandlerFunc(h.serve))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			read.ServeHTTP(w, r)
			return
		}
		write.ServeHTTP(w, r)
	})
}

func ownerAlertsRoute(path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 || len(parts) > 5 || parts[0] != "api" || parts[1] != "alerts" {
		return false
	}
	if parts[2] == "acknowledgements" {
		return len(parts) == 3
	}
	if parts[2] == "rules" {
		return len(parts) == 3 || len(parts) == 4
	}
	if parts[2] != "events" {
		return false
	}
	return len(parts) == 3 || len(parts) == 4 || (len(parts) == 5 && parts[4] == "ack")
}

func (h *ownerAlerts) serve(w http.ResponseWriter, r *http.Request) {
	principal, err := ownerPrincipal(r)
	if err != nil {
		writeUnauthorized(w, r)
		return
	}
	if !allowRate(h.limiter, "owner:"+principal, w, r) {
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) == 3 {
		switch parts[2] {
		case "rules":
			h.ruleCollection(w, r, principal)
		case "events":
			h.eventCollection(w, r)
		case "acknowledgements":
			h.acknowledgeAll(w, r)
		default:
			writeRouteNotFound(w, r)
		}
		return
	}
	if len(parts) == 4 && parts[2] == "rules" {
		if !uuidPattern.MatchString(parts[3]) {
			writeNotFoundProblem(w, r)
			return
		}
		h.ruleResource(w, r, parts[3])
		return
	}
	if len(parts) == 4 && parts[2] == "events" {
		h.getEvent(w, r, parts[3])
		return
	}
	if len(parts) == 5 && parts[2] == "events" && parts[4] == "ack" {
		if !uuidPattern.MatchString(parts[3]) {
			writeNotFoundProblem(w, r)
			return
		}
		if r.Method != http.MethodPut {
			methodNotAllowed(w, r, http.MethodPut)
			return
		}
		h.acknowledge(w, r, strings.ToLower(parts[3]))
		return
	}
	writeRouteNotFound(w, r)
}

// getEvent returns one alert event with its ETag (GET /api/alerts/events/{id}).
func (h *ownerAlerts) getEvent(w http.ResponseWriter, r *http.Request, id string) {
	if !uuidPattern.MatchString(id) {
		writeNotFoundProblem(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r, http.MethodGet)
		return
	}
	event, etag, err := h.store.GetEvent(r.Context(), strings.ToLower(id))
	if err != nil {
		writeAlertError(w, r, err)
		return
	}
	w.Header().Set("ETag", etag)
	writeEnvelope(w, http.StatusOK, "Success", event)
}

func (h *ownerAlerts) ruleCollection(w http.ResponseWriter, r *http.Request, principal string) {
	switch r.Method {
	case http.MethodGet:
		page, size, ok := paging(w, r)
		if !ok {
			return
		}
		items, total, err := h.store.ListRules(r.Context(), page, size)
		if err != nil {
			writeAlertError(w, r, err)
			return
		}
		writePage(w, items, page, size, total)
	case http.MethodPost:
		in, ok := decodeAlertRule(w, r)
		if !ok {
			return
		}
		key, ok := idempotencyKey(w, r)
		if !ok {
			return
		}
		data, _, err := h.store.CreateRule(r.Context(), principal, key, in)
		if err != nil {
			writeAlertError(w, r, err)
			return
		}
		var created struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &created) != nil || created.ID == "" {
			writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "Internal failure; safe detail only.")
			return
		}
		w.Header().Set("Location", "/api/alerts/rules/"+created.ID)
		writeEnvelope(w, http.StatusCreated, "Alert rule created", data)
	default:
		methodNotAllowed(w, r, http.MethodGet, http.MethodPost)
	}
}

func (h *ownerAlerts) ruleResource(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		rule, etag, err := h.store.GetRule(r.Context(), strings.ToLower(id))
		if err != nil {
			writeAlertError(w, r, err)
			return
		}
		w.Header().Set("ETag", etag)
		writeEnvelope(w, http.StatusOK, "Success", rule)
	case http.MethodPut:
		ifMatch, ok := requireIfMatch(w, r)
		if !ok {
			return
		}
		in, ok := decodeAlertRule(w, r)
		if !ok {
			return
		}
		// decodeAlertRule rejects an explicit null, empty or unknown engine, so an empty
		// engine here means the field was omitted: keep the pin of the If-Match revision.
		in.KeepEngine = in.Engine == ""
		rule, etag, err := h.store.ReplaceRule(r.Context(), strings.ToLower(id), in, ifMatch)
		if err != nil {
			writeAlertError(w, r, err)
			return
		}
		w.Header().Set("ETag", etag)
		writeEnvelope(w, http.StatusOK, "Alert rule replaced", rule)
	case http.MethodDelete:
		ifMatch, ok := requireIfMatch(w, r)
		if !ok {
			return
		}
		if err := h.store.DeleteRule(r.Context(), strings.ToLower(id), ifMatch); err != nil {
			writeAlertError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		methodNotAllowed(w, r, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

func (h *ownerAlerts) eventCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, r, http.MethodGet)
		return
	}
	page, size, ok := paging(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	filter, ok := eventFilterFrom(w, r, q.Get("state"), q.Get("severity"), q.Get("node"), q.Get("isp"), q.Get("ongoing"), q.Get("unacked"), q.Get("asOf"))
	if !ok || !eventCursorFrom(w, r, &filter, q.Get("cursorTs"), q.Get("cursorId")) {
		return
	}
	items, total, err := h.store.ListEvents(r.Context(), filter, page, size)
	if err != nil {
		writeAlertError(w, r, err)
		return
	}
	writePage(w, items, page, size, total)
}

// eventCursorFrom applies the optional keyset cursor: cursorTs and cursorId are the timestamp and ID of the last event
// shown, and the page continues strictly after it. Both or neither must be given.
func eventCursorFrom(w http.ResponseWriter, r *http.Request, filter *alerts.EventFilter, ts, id string) bool {
	if ts == "" && id == "" {
		return true
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	id = strings.ToLower(id)
	if err != nil || !uuidPattern.MatchString(id) {
		invalid(w, r, "cursorTs and cursorId must be the timestamp and ID of the last event shown.")
		return false
	}
	filter.CursorTS, filter.CursorID = at.UTC(), id
	return true
}

func (h *ownerAlerts) acknowledge(w http.ResponseWriter, r *http.Request, id string) {
	ifMatch, ok := requireIfMatch(w, r)
	if !ok {
		return
	}
	var input struct {
		Acked *bool `json:"acked"`
	}
	if !decodeExactJSON(w, r, &input, "acked") {
		return
	}
	if input.Acked == nil {
		invalid(w, r, "acked is required and must be a boolean.")
		return
	}
	event, etag, err := h.store.Acknowledge(r.Context(), id, *input.Acked, ifMatch)
	if err != nil {
		writeAlertError(w, r, err)
		return
	}
	w.Header().Set("ETag", etag)
	writeEnvelope(w, http.StatusOK, "Alert acknowledgement updated", event)
}

type alertRuleWire struct {
	Name     *string         `json:"name"`
	Metric   *string         `json:"metric"`
	Op       *string         `json:"op"`
	Value    *float64        `json:"value"`
	ForTests *int            `json:"forTests"`
	Nodes    json.RawMessage `json:"nodes"`
	Severity *string         `json:"severity"`
	Channels *[]string       `json:"channels"`
	Enabled  *bool           `json:"enabled"`
	Engine   json.RawMessage `json:"engine"`
}

func (wire alertRuleWire) complete() bool {
	return wire.Name != nil && wire.Metric != nil && wire.Op != nil && wire.Value != nil && wire.ForTests != nil &&
		len(wire.Nodes) != 0 && wire.Severity != nil && wire.Channels != nil && wire.Enabled != nil
}

func decodeAlertRule(w http.ResponseWriter, r *http.Request) (alerts.RuleInput, bool) {
	var wire alertRuleWire
	if !decodeExactJSON(w, r, &wire, "name", "metric", "op", "value", "forTests", "nodes", "severity", "channels", "enabled", "engine") {
		return alerts.RuleInput{}, false
	}
	if !wire.complete() {
		invalid(w, r, "All alert rule fields are required.")
		return alerts.RuleInput{}, false
	}
	in := alerts.RuleInput{Name: *wire.Name, Metric: *wire.Metric, Op: *wire.Op, Value: *wire.Value, ForTests: *wire.ForTests,
		Severity: *wire.Severity, Channels: *wire.Channels, Enabled: *wire.Enabled}
	if wire.Engine != nil && (json.Unmarshal(wire.Engine, &in.Engine) != nil || in.Engine == "") {
		invalid(w, r, "An explicit engine must be a non-empty string.")
		return alerts.RuleInput{}, false
	}
	if bytes.Equal(bytes.TrimSpace(wire.Nodes), []byte(`"all"`)) {
		in.AllNodes = true
	} else if err := json.Unmarshal(wire.Nodes, &in.NodeIDs); err != nil || in.NodeIDs == nil {
		invalid(w, r, "nodes must be \"all\" or a list of node IDs.")
		return alerts.RuleInput{}, false
	}
	if _, err := alerts.NormalizeRule(in); err != nil {
		invalid(w, r, "The alert rule configuration is invalid.")
		return alerts.RuleInput{}, false
	}
	return in, true
}

func decodeExactJSON(w http.ResponseWriter, r *http.Request, target any, fields ...string) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxNodeRequestBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIProblem(w, r, http.StatusRequestEntityTooLarge, "Request too large", "The request body exceeds the allowed size.")
		} else {
			writeAPIProblem(w, r, http.StatusBadRequest, "Bad request", "The JSON request body is invalid.")
		}
		return false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil || object == nil {
		writeAPIProblem(w, r, http.StatusBadRequest, "Bad request", "The JSON request body is invalid.")
		return false
	}
	allowed := make(map[string]bool, len(fields))
	for _, field := range fields {
		allowed[field] = true
	}
	for field := range object {
		if !allowed[field] {
			writeAPIProblem(w, r, http.StatusBadRequest, "Bad request", "The JSON request body contains an unknown field.")
			return false
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeAPIProblem(w, r, http.StatusBadRequest, "Bad request", "The JSON request body is invalid.")
		return false
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		writeAPIProblem(w, r, http.StatusBadRequest, "Bad request", "The request body must contain one JSON value.")
		return false
	}
	return true
}

func writeAlertError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, alerts.ErrNotFound):
		writeNotFoundProblem(w, r)
	case errors.Is(err, alerts.ErrStale):
		writeProblemResponse(w, http.StatusPreconditionFailed, problemResponse{Type: "/problems/stale", Title: "ETag does not match",
			Status: http.StatusPreconditionFailed, Detail: "ETag does not match.", TraceID: requestIDFromContext(r.Context())})
	case errors.Is(err, alerts.ErrConflict):
		writeAPIProblem(w, r, http.StatusConflict, "Conflict", "The request conflicts with current alert state.")
	case errors.Is(err, alerts.ErrInvalid):
		invalid(w, r, "The alert request is invalid.")
	default:
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "Internal failure; safe detail only.")
	}
}

// acknowledgeAll starts the bulk acknowledgement of the events that are open now and returns the job to poll.
func (h *ownerAlerts) acknowledgeAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, r, http.MethodPost)
		return
	}
	body, ok := readAckRequestBody(w, r)
	if !ok {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	// An empty body or {} keeps the historical acknowledge-everything request; any other body is a selection.
	var fields map[string]json.RawMessage
	if len(bytes.TrimSpace(body)) != 0 && (json.Unmarshal(body, &fields) != nil || fields == nil || len(fields) != 0) {
		var wire ackSelectionWire
		if !decodeExactJSON(w, r, &wire, "preview", "ids", "severity", "node", "isp", "ongoing", "asOf") {
			return
		}
		h.acknowledgeSelected(w, r, wire)
		return
	}
	if _, ok := idempotencyKey(w, r); !ok {
		return
	}
	id, err := h.store.AcknowledgeAll(r.Context())
	if err != nil {
		writeAlertError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/jobs/"+id)
	writeEnvelope(w, http.StatusAccepted, "Acknowledgement started", map[string]any{"id": id, "status": "succeeded", "error": nil})
}

// readAckRequestBody reads the acknowledgement body once and rejects bodies over the request size limit.
func readAckRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxNodeRequestBody+1))
	if err != nil {
		writeAPIProblem(w, r, http.StatusBadRequest, "Bad request", "The JSON request body is invalid.")
		return nil, false
	}
	if int64(len(body)) > maxNodeRequestBody {
		writeAPIProblem(w, r, http.StatusRequestEntityTooLarge, "Request too large", "The request body exceeds the allowed size.")
		return nil, false
	}
	return body, true
}

// eventFilterFrom validates the activity filters shared by the event list and selective acknowledgement. ongoing and
// unacked are independent "true"/"false" filters; when either is set an omitted state means all, otherwise open.
func eventFilterFrom(w http.ResponseWriter, r *http.Request, state, severity, node, isp, ongoing, unacked, asOf string) (alerts.EventFilter, bool) {
	filter := alerts.EventFilter{State: alertEventStateDefault(state, ongoing, unacked), Severity: severity, NodeID: strings.ToLower(node), ISPID: strings.ToLower(isp), Ongoing: ongoing, Unacked: unacked}
	if detail := alertEventFilterProblem(filter); detail != "" {
		invalid(w, r, detail)
		return alerts.EventFilter{}, false
	}
	if asOf != "" {
		at, err := time.Parse(time.RFC3339Nano, asOf)
		if err != nil {
			invalid(w, r, "asOf must be an RFC 3339 timestamp.")
			return alerts.EventFilter{}, false
		}
		filter.AsOf = at.UTC()
	}
	return filter, true
}

// alertEventStateDefault keeps an explicit state; otherwise ongoing or unacked selects all and the historical default is open.
func alertEventStateDefault(state, ongoing, unacked string) string {
	if state != "" {
		return state
	}
	if ongoing != "" || unacked != "" {
		return "all"
	}
	return "open"
}

// alertEventFilterProblem returns the first validation detail for filter, or "" when it is valid.
func alertEventFilterProblem(filter alerts.EventFilter) string {
	if detail := alertEventScopeProblem(filter); detail != "" {
		return detail
	}
	return alertEventFlagProblem(filter.State, filter.Ongoing, filter.Unacked)
}

// alertEventScopeProblem validates the state, severity, node and ISP filters in their historical order.
func alertEventScopeProblem(filter alerts.EventFilter) string {
	if filter.State != "open" && filter.State != "all" {
		return "state must be open or all."
	}
	if !alertSeverityFilterValid(filter.Severity) {
		return "severity must be info, warn or crit."
	}
	if filter.NodeID != "" && !uuidPattern.MatchString(filter.NodeID) {
		return "node must be a valid node ID."
	}
	if filter.ISPID != "" && !uuidPattern.MatchString(filter.ISPID) {
		return "isp must be a valid ISP ID."
	}
	return ""
}

func alertSeverityFilterValid(severity string) bool {
	return severity == "" || severity == "info" || severity == "warn" || severity == "crit"
}

// alertEventFlagProblem validates the ongoing and unacked flags and their combination with state.
func alertEventFlagProblem(state, ongoing, unacked string) string {
	if !alertBoolFilterValid(ongoing) || !alertBoolFilterValid(unacked) {
		return "ongoing and unacked must be true or false."
	}
	if state == "open" && unacked == "false" {
		return "state=open cannot be combined with unacked=false."
	}
	return ""
}

func alertBoolFilterValid(value string) bool {
	return value == "" || value == "true" || value == "false"
}

type ackSelectionWire struct {
	Preview  bool     `json:"preview"`
	IDs      []string `json:"ids"`
	Severity string   `json:"severity"`
	Node     string   `json:"node"`
	ISP      string   `json:"isp"`
	Ongoing  *bool    `json:"ongoing"`
	AsOf     string   `json:"asOf"`
}

// acknowledgeSelected previews the unacknowledged events matching a filter without changing anything, or acknowledges
// only the confirmed IDs that still match. Invalid, unkeyed or cancelled requests never reach the store write.
func (h *ownerAlerts) acknowledgeSelected(w http.ResponseWriter, r *http.Request, wire ackSelectionWire) {
	selective, ok := h.store.(OwnerAlertsSelectiveAck)
	if !ok {
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "Internal failure; safe detail only.")
		return
	}
	filter, ok := eventFilterFrom(w, r, "all", wire.Severity, wire.Node, wire.ISP, ackOngoingFilter(wire.Ongoing), "true", wire.AsOf)
	if !ok {
		return
	}
	if wire.Preview {
		previewSelectedAcknowledgement(w, r, selective, filter, wire.IDs)
		return
	}
	confirmSelectedAcknowledgement(w, r, selective, filter, wire.IDs)
}

// ackOngoingFilter maps the optional ongoing selection to the shared "true"/"false" filter value.
func ackOngoingFilter(ongoing *bool) string {
	if ongoing == nil {
		return ""
	}
	if *ongoing {
		return "true"
	}
	return "false"
}

// previewSelectedAcknowledgement returns the matching unacknowledged scope without changing anything.
func previewSelectedAcknowledgement(w http.ResponseWriter, r *http.Request, selective OwnerAlertsSelectiveAck, filter alerts.EventFilter, ids []string) {
	if ids != nil {
		invalid(w, r, "A preview cannot include ids.")
		return
	}
	scope, err := selective.PreviewAcknowledge(r.Context(), filter)
	if err != nil {
		writeAlertError(w, r, err)
		return
	}
	writeEnvelope(w, http.StatusOK, "Success", scope)
}

// confirmSelectedAcknowledgement acknowledges the validated, keyed IDs that still match filter.
func confirmSelectedAcknowledgement(w http.ResponseWriter, r *http.Request, selective OwnerAlertsSelectiveAck, filter alerts.EventFilter, requested []string) {
	ids, ok := normalizeAckIDs(w, r, requested)
	if !ok {
		return
	}
	if _, ok := idempotencyKey(w, r); !ok {
		return
	}
	if err := r.Context().Err(); err != nil {
		writeAlertError(w, r, err)
		return
	}
	id, acknowledged, err := selective.AcknowledgeSelected(r.Context(), filter, ids)
	if err != nil {
		writeAlertError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/jobs/"+id)
	writeEnvelope(w, http.StatusAccepted, "Acknowledgement started", map[string]any{"id": id, "status": "succeeded", "error": nil, "acknowledged": acknowledged, "requested": len(ids)})
}

// normalizeAckIDs lowercases 1 to alerts.MaxAckIDs confirmed IDs and rejects invalid or duplicate ones.
func normalizeAckIDs(w http.ResponseWriter, r *http.Request, requested []string) ([]string, bool) {
	if len(requested) < 1 || len(requested) > alerts.MaxAckIDs {
		invalid(w, r, "ids must list 1 to 500 previewed event IDs.")
		return nil, false
	}
	ids := make([]string, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, id := range requested {
		id = strings.ToLower(id)
		if !uuidPattern.MatchString(id) || seen[id] {
			invalid(w, r, "ids must be distinct event IDs.")
			return nil, false
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, true
}
