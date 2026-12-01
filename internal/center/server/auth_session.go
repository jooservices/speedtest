package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jooservices/speedtest/internal/center/apitoken"
	"github.com/jooservices/speedtest/internal/center/auth"
)

// requireOwner applies the same origin, session and CSRF checks used by the
// owner authentication routes to session-protected node operations. A viewer session is refused with 403.
func (s *serverAuth) requireOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principal, ok := apitoken.PrincipalFromContext(r.Context()); ok {
			next.ServeHTTP(w, r.WithContext(withOwnerIdentity(r.Context(), principal.UserID, auth.RoleOwner)))
			return
		}
		if !s.transportAllowed(w, r) {
			return
		}
		if !s.sameOrigin(r) {
			writeForbidden(w, r)
			return
		}
		_, session, ok := s.validSessionAndCSRF(w, r)
		if !ok {
			return
		}
		if session.Identity == nil || session.Identity.ID == "" {
			writeUnauthorized(w, r)
			return
		}
		if session.Identity.Role != auth.RoleOwner {
			// A viewer reads only. A missing role counts as a viewer: an account is never an owner by default.
			markAuditRejected(r.Context())
			writeReadOnlyForbidden(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(withOwnerIdentity(r.Context(), session.Identity.ID, session.Identity.Role)))
	})
}

// requireSession admits requests that carry a valid signed-in session cookie, owner or viewer. It is meant for
// read-only (safe method) routes, so unlike requireOwner it needs no CSRF token or origin check.
func (s *serverAuth) requireSession(next http.Handler) http.Handler {
	return s.sessionGate(next, false)
}

// requireOwnerSession is requireSession for a read route that a viewer must not use, because it lists accounts,
// tokens, installs or the audit log: a viewer session gets 403.
func (s *serverAuth) requireOwnerSession(next http.Handler) http.Handler {
	return s.sessionGate(next, true)
}

// sessionGate is the shared session check of the read routes; ownersOnly refuses every role but the owner.
func (s *serverAuth) sessionGate(next http.Handler, ownersOnly bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if principal, ok := apitoken.PrincipalFromContext(r.Context()); ok {
			next.ServeHTTP(w, r.WithContext(withOwnerIdentity(r.Context(), principal.UserID, auth.RoleOwner)))
			return
		}
		if !s.transportAllowed(w, r) {
			return
		}
		_, session, ok := s.cookieSession(w, r)
		if !ok {
			return
		}
		if session.Identity == nil || session.Identity.ID == "" {
			writeUnauthorized(w, r)
			return
		}
		if ownersOnly && session.Identity.Role != auth.RoleOwner {
			writeReadOnlyForbidden(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(withOwnerIdentity(r.Context(), session.Identity.ID, session.Identity.Role)))
	})
}

// transportAllowed checks what every session route needs before it reads a cookie: an authentication service, and HTTPS
// where it is required. It has answered the request when it returns false.
func (s *serverAuth) transportAllowed(w http.ResponseWriter, r *http.Request) bool {
	if s.service == nil {
		writeProblemResponse(w, http.StatusServiceUnavailable, problemResponse{
			Type: "/problems/servererror", Title: "Service unavailable", Status: http.StatusServiceUnavailable,
			Detail: "Authentication service is not configured.", TraceID: requestIDFromContext(r.Context()),
		})
		return false
	}
	if s.requireHTTPS && !s.isHTTPS(r) {
		writeProblemResponse(w, http.StatusForbidden, problemResponse{
			Type: "/problems/forbidden", Title: "HTTPS required", Status: http.StatusForbidden,
			Detail: "HTTPS is required outside local and test environments.", TraceID: requestIDFromContext(r.Context()),
		})
		return false
	}
	return true
}

// ownerRoleContextKey carries the role of the signed-in account next to ownerIdentityContextKey.
type ownerRoleContextKey struct{}

func withOwnerIdentity(ctx context.Context, id, role string) context.Context {
	return context.WithValue(context.WithValue(ctx, ownerIdentityContextKey{}, id), ownerRoleContextKey{}, role)
}

// cookieSession reads and validates the session cookie. It has answered the request (401, or 500 when the session store
// fails) when ok is false.
func (s *serverAuth) cookieSession(w http.ResponseWriter, r *http.Request) (string, auth.SessionView, bool) {
	token, present, invalid := readSessionCookie(r)
	if !present || invalid {
		if invalid {
			s.clearCookie(w, r)
		}
		writeUnauthorized(w, r)
		return "", auth.SessionView{}, false
	}
	session, err := s.service.Session(r.Context(), token)
	if errors.Is(err, auth.ErrInvalidSession) {
		s.clearCookie(w, r)
		writeUnauthorized(w, r)
		return "", auth.SessionView{}, false
	}
	if err != nil {
		writeAuthInternalError(w, r)
		return "", auth.SessionView{}, false
	}
	return token, session, true
}

func (s *serverAuth) validSessionAndCSRF(w http.ResponseWriter, r *http.Request) (string, auth.SessionView, bool) {
	if principal, ok := apitoken.PrincipalFromContext(r.Context()); ok {
		return principal.TokenID, auth.SessionView{Identity: &auth.Identity{ID: principal.UserID, Email: principal.Email, Role: auth.RoleOwner}}, true
	}
	token, session, ok := s.cookieSession(w, r)
	if !ok {
		return "", auth.SessionView{}, false
	}
	csrf := r.Header.Get("X-CSRF-Token")
	if csrf == "" || !auth.MatchCSRF(csrf, session.CSRFToken) {
		writeForbidden(w, r)
		return "", auth.SessionView{}, false
	}
	return token, session, true
}

func readSessionCookie(r *http.Request) (token string, present, invalid bool) {
	var found []*http.Cookie
	for _, cookie := range r.Cookies() {
		if cookie.Name == sessionCookieName {
			found = append(found, cookie)
		}
	}
	if len(found) == 0 {
		return "", false, false
	}
	if len(found) != 1 || found[0].Value == "" {
		return "", true, true
	}
	return found[0].Value, true, false
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, session auth.SessionView) {
	setSessionCookieSecure(w, session, requestIsHTTPS(r, ""))
}

func setSessionCookieSecure(w http.ResponseWriter, session auth.SessionView, secure bool) {
	maxAge := int(time.Until(session.ExpiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: session.Token, Path: "/", Expires: session.ExpiresAt.UTC(), MaxAge: maxAge,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookieSecure(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookieName, Value: "", Path: "/", Expires: time.Unix(1, 0).UTC(), MaxAge: -1,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
}

func (s *serverAuth) setCookie(w http.ResponseWriter, r *http.Request, session auth.SessionView) {
	setSessionCookieSecure(w, session, s.isHTTPS(r))
}

func (s *serverAuth) clearCookie(w http.ResponseWriter, r *http.Request) {
	clearSessionCookieSecure(w, s.isHTTPS(r))
}
