package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/jooservices/speedtest/internal/center/geo"
	"github.com/jooservices/speedtest/internal/center/ipapi"
)

// OwnerIPStore is the dashboard-side IP and location API; all routes are read-only and need a session.
type OwnerIPStore interface {
	History(ctx context.Context, node string, page, size int) ([]map[string]any, int, error)
	Addresses(ctx context.Context, node string, page, size int) ([]map[string]any, int, error)
	Map(ctx context.Context, node string) ([]map[string]any, error)
	Lookup(ctx context.Context, ip string) (map[string]any, error)
	Providers(ctx context.Context) ([]geo.ProviderStatus, error)
}

type ownerIP struct {
	store   OwnerIPStore
	limiter *nodeRateLimiter
}

func newOwnerIPHandler(store OwnerIPStore, auth *serverAuth) http.Handler {
	h := &ownerIP{store: store, limiter: newOwnerRateLimiter()}
	return ownerReader(auth, h.limiter, h.serve)
}

func ownerIPRoute(path string) bool {
	switch path {
	case "/api/ip/history", "/api/ip/addresses", "/api/ip/lookup", "/api/ip/map", "/api/ip/providers":
		return true
	}
	return false
}

func (h *ownerIP) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/ip/lookup":
		h.lookup(w, r)
	case "/api/ip/map":
		node, ok := ipNodeFilter(w, r)
		if !ok {
			return
		}
		items, err := h.store.Map(r.Context(), node)
		if err != nil {
			writeIPError(w, r, err)
			return
		}
		writeEnvelope(w, http.StatusOK, "Success", items)
	case "/api/ip/providers":
		providers, err := h.store.Providers(r.Context())
		if err != nil {
			writeIPError(w, r, err)
			return
		}
		writeProviders(w, r, providers, h.store)
	default:
		h.list(w, r)
	}
}

// offlineDatabaseReporter is optionally implemented by an OwnerIPStore that can report its active offline editions.
type offlineDatabaseReporter interface {
	OfflineDatabases(ctx context.Context) map[string]string
}

// writeProviders answers GET /api/ip/providers: the provider array, plus meta.offlineDatabases only
// when the caller opts in with ?include=offlineDatabases and the store reports it.
func writeProviders(w http.ResponseWriter, r *http.Request, providers []geo.ProviderStatus, store OwnerIPStore) {
	meta := map[string]any{}
	if reporter, ok := store.(offlineDatabaseReporter); ok && r.URL.Query().Get("include") == "offlineDatabases" {
		meta["offlineDatabases"] = cleanEditions(reporter.OfflineDatabases(r.Context()))
	}
	writeJSON(w, http.StatusOK, apiEnvelope{Success: true, Code: http.StatusOK, Message: "Success", Data: providers, Meta: meta})
}

// cleanEditions keeps only the city and asn keys, so a store cannot add other keys to the response.
func cleanEditions(in map[string]string) map[string]string {
	out := map[string]string{}
	for _, key := range []string{geo.EditionCity, geo.EditionASN} {
		if value, ok := in[key]; ok && value != "" {
			out[key] = value
		}
	}
	return out
}

// ipNodeFilter reads the optional single-node filter.
func ipNodeFilter(w http.ResponseWriter, r *http.Request) (string, bool) {
	values, present := r.URL.Query()["node"]
	if !present {
		return "", true
	}
	if len(values) != 1 || !uuidPattern.MatchString(values[0]) {
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "node must be a single node ID.")
		return "", false
	}
	return values[0], true
}

func (h *ownerIP) list(w http.ResponseWriter, r *http.Request) {
	node, ok := ipNodeFilter(w, r)
	if !ok {
		return
	}
	page, size, ok := paging(w, r)
	if !ok {
		return
	}
	var items []map[string]any
	var total int
	var err error
	if r.URL.Path == "/api/ip/history" {
		items, total, err = h.store.History(r.Context(), node, page, size)
	} else {
		items, total, err = h.store.Addresses(r.Context(), node, page, size)
	}
	if err != nil {
		writeIPError(w, r, err)
		return
	}
	writePage(w, items, page, size, total)
}

func (h *ownerIP) lookup(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()["ip"]
	if len(values) != 1 {
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "ip must be supplied once, as an IPv4 or IPv6 address.")
		return
	}
	geo, err := h.store.Lookup(r.Context(), values[0])
	if err != nil {
		writeIPError(w, r, err)
		return
	}
	if geo == nil {
		writeEnvelope(w, http.StatusOK, "No location is known for this address", nil)
		return
	}
	writeEnvelope(w, http.StatusOK, "Success", geo)
}

func writeIPError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ipapi.ErrInvalid) {
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "ip must be an IPv4 or IPv6 address literal; host names are never resolved.")
		return
	}
	writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "Internal failure; safe detail only.")
}
