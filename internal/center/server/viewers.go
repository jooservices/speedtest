package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jooservices/speedtest/internal/center/auth"
)

// ViewerAccounts is what the owner API needs to manage read-only accounts.
type ViewerAccounts interface {
	Create(ctx context.Context, email, password string) (auth.Viewer, error)
	List(ctx context.Context, page, size int) ([]auth.Viewer, int, error)
	Remove(ctx context.Context, id string) error
}

type viewers struct {
	accounts ViewerAccounts
}

// viewerInput is the request to create a viewer: an e-mail address and an initial password.
type viewerInput struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// newViewerHandler serves /api/viewers for the owner's session only: an API access token never manages accounts.
func newViewerHandler(accounts ViewerAccounts, auth *serverAuth) http.Handler {
	return newViewerHandlerWithLimiter(accounts, auth, newOwnerRateLimiter())
}

func newViewerHandlerWithLimiter(accounts ViewerAccounts, auth *serverAuth, limiter *nodeRateLimiter) http.Handler {
	h := &viewers{accounts: accounts}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) != 0 {
			writeBearerUnauthorized(w, r)
			return
		}
		if r.URL.Path == "/api/viewers" {
			switch r.Method {
			case http.MethodGet:
				ownerOnlyReader(auth, limiter, h.list).ServeHTTP(w, r)
			case http.MethodPost:
				auth.requireOwner(http.HandlerFunc(h.create)).ServeHTTP(w, r)
			default:
				methodNotAllowed(w, r, "GET, POST")
			}
			return
		}
		const prefix = "/api/viewers/"
		id := strings.TrimPrefix(r.URL.Path, prefix)
		if !strings.HasPrefix(r.URL.Path, prefix) || id == "" || strings.Contains(id, "/") {
			writeNotFoundProblem(w, r)
			return
		}
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, r, http.MethodDelete)
			return
		}
		auth.requireOwner(http.HandlerFunc(h.remove)).ServeHTTP(w, r)
	})
}

func viewerRoute(path string) bool {
	return path == "/api/viewers" || strings.HasPrefix(path, "/api/viewers/")
}

func (h *viewers) list(w http.ResponseWriter, r *http.Request) {
	page, size, ok := paging(w, r)
	if !ok {
		return
	}
	items, total, err := h.accounts.List(r.Context(), page, size)
	if err != nil {
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "The viewer list could not be loaded.")
		return
	}
	writePage(w, items, page, size, total)
}

func (h *viewers) create(w http.ResponseWriter, r *http.Request) {
	var input viewerInput
	if !decodeOwnerBody(w, r, &input, "viewer request") {
		return
	}
	item, err := h.accounts.Create(r.Context(), input.Email, input.Password)
	switch {
	case errors.Is(err, auth.ErrInvalidEmail):
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "Provide a valid e-mail address.")
		return
	case errors.Is(err, auth.ErrPasswordPolicy):
		writeAPIProblem(w, r, http.StatusUnprocessableEntity, "Validation failed", "Provide an initial password that meets the password policy.")
		return
	case errors.Is(err, auth.ErrEmailTaken):
		writeAPIProblem(w, r, http.StatusConflict, "Conflict", "An account with this e-mail address already exists.")
		return
	case err != nil:
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "The viewer could not be created.")
		return
	}
	setAuditTargetID(r.Context(), item.ID)
	w.Header().Set("Location", "/api/viewers/"+item.ID)
	writeSuccess(w, r, http.StatusCreated, "Viewer created.", item)
}

func (h *viewers) remove(w http.ResponseWriter, r *http.Request) {
	parsed, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, "/api/viewers/"))
	if err != nil {
		writeNotFoundProblem(w, r)
		return
	}
	err = h.accounts.Remove(r.Context(), parsed.String())
	if errors.Is(err, auth.ErrNotFound) {
		writeNotFoundProblem(w, r)
		return
	}
	if err != nil {
		writeAPIProblem(w, r, http.StatusInternalServerError, "Internal failure", "The viewer could not be removed.")
		return
	}
	setAuditTargetID(r.Context(), parsed.String())
	w.WriteHeader(http.StatusNoContent)
}
