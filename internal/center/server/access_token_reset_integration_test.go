//go:build integration

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/apitoken"
	"github.com/jooservices/speedtest/internal/center/auth"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
)

// bodyGate blocks in Read until release is closed. The handler has already accepted the session by then, so a
// test can change credentials or hold the account lock before the token insert path continues.
type bodyGate struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	rest    []byte
}

func (g *bodyGate) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	g.once.Do(func() { close(g.started) })
	<-g.release
	if len(g.rest) == 0 {
		return 0, io.EOF
	}
	n := copy(p, g.rest)
	g.rest = g.rest[n:]
	return n, nil
}

type heldTokenRequest struct {
	release chan struct{}
	started chan struct{}
	done    chan *httptest.ResponseRecorder
	exited  chan struct{}
	once    sync.Once
}

func (h *heldTokenRequest) unblock() {
	h.once.Do(func() { close(h.release) })
}

// stop releases the body and waits for the handler goroutine, so no request outlives the fixture database.
func (h *heldTokenRequest) stop(t *testing.T) {
	h.unblock()
	select {
	case <-h.exited:
	case <-time.After(10 * time.Second):
		t.Error("token create handler was still running at cleanup")
	}
}

func (h *heldTokenRequest) waitUntilBlocked(t *testing.T) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(10 * time.Second):
		t.Fatal("token create did not reach its request body")
	}
}

func (h *heldTokenRequest) finish(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	h.unblock()
	select {
	case response := <-h.done:
		return response
	case <-time.After(10 * time.Second):
		t.Fatal("token create did not finish after its body was released")
	}
	return nil
}

type tokenResetFixture struct {
	pool    *pgxpool.Pool
	ctx     context.Context
	handler http.Handler
	session string
	csrf    string
	userID  string
}

func newTokenResetFixture(t *testing.T) *tokenResetFixture {
	t.Helper()
	pool, ctx, _ := openServerIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	const userID = "00000000-0000-4000-8000-000000000901"
	insertResetOwner(t, pool, ctx, userID)
	handler := newResetHandler(t, pool)
	session, csrf := loginIntegrationOwner(t, handler)
	return &tokenResetFixture{pool: pool, ctx: ctx, handler: handler, session: session, csrf: csrf, userID: userID}
}

func insertResetOwner(t *testing.T, pool *pgxpool.Pool, ctx context.Context, userID string) {
	t.Helper()
	passwordHash, err := auth.HashPassword("integration test owner password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users(id,email,password_hash) VALUES ($1,'owner@example.test',$2)`, userID, passwordHash); err != nil {
		t.Fatal(err)
	}
}

func newResetHandler(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	authStore, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(authStore, auth.Config{SessionTTL: time.Hour, LoginMaxAttempts: 5, LoginWindow: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return NewHandler(Options{Auth: authService, AccessTokens: &apitoken.Store{DB: pool}})
}

func (fx *tokenResetFixture) holdTokenCreate(t *testing.T, name string) *heldTokenRequest {
	t.Helper()
	held := &heldTokenRequest{release: make(chan struct{}), started: make(chan struct{}), done: make(chan *httptest.ResponseRecorder, 1), exited: make(chan struct{})}
	t.Cleanup(func() { held.stop(t) })
	gate := &bodyGate{started: held.started, release: held.release, rest: []byte(`{"name":"` + name + `","scope":"read"}`)}
	request := httptest.NewRequest(http.MethodPost, "http://center.test/api/access-tokens", gate)
	ownerHTTPWrite(request, fx.session, fx.csrf)
	go serveHeldTokenCreate(fx.handler, request, held)
	return held
}

func serveHeldTokenCreate(handler http.Handler, request *http.Request, held *heldTokenRequest) {
	defer close(held.exited)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	held.done <- response
}

func (fx *tokenResetFixture) createToken(t *testing.T, name string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://center.test/api/access-tokens", strings.NewReader(`{"name":"`+name+`","scope":"read"}`))
	ownerHTTPWrite(request, fx.session, fx.csrf)
	response := httptest.NewRecorder()
	fx.handler.ServeHTTP(response, request)
	return response
}

func (fx *tokenResetFixture) ordinaryUnauthorized(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://center.test/api/access-tokens", strings.NewReader(`{"name":"ordinary","scope":"read"}`))
	request.Header.Set("Origin", "http://center.test")
	request.Host = "center.test"
	response := httptest.NewRecorder()
	fx.handler.ServeHTTP(response, request)
	return response
}

func (fx *tokenResetFixture) tokensNamed(t *testing.T, name string) int {
	t.Helper()
	var count int
	if err := fx.pool.QueryRow(fx.ctx, `SELECT count(*) FROM api_access_tokens WHERE user_id=$1 AND name=$2`, fx.userID, name).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (fx *tokenResetFixture) changeOwnerPassword(t *testing.T) {
	t.Helper()
	body := `{"currentPassword":"integration test owner password","newPassword":"a different owner password"}`
	request := httptest.NewRequest(http.MethodPost, "http://center.test/api/auth/password", strings.NewReader(body))
	ownerHTTPWrite(request, fx.session, fx.csrf)
	response := httptest.NewRecorder()
	fx.handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("password change status = %d", response.Code)
	}
}

// resetOwnerPassword commits a password update and auth.ResetCredentialsTx in one transaction, the storage-level
// shape of reset-owner-password. It is not a CLI test; TestResetOwnerPasswordIntegration in cmd/center runs the
// command handler.
func (fx *tokenResetFixture) resetOwnerPassword(t *testing.T) {
	t.Helper()
	hash, err := auth.HashPassword("replacement owner password 42")
	if err != nil {
		t.Fatal(err)
	}
	fx.commitCredentialReset(t, func(tx pgx.Tx) {
		if _, err := tx.Exec(fx.ctx, `UPDATE users SET password_hash=$2, updated_at=now() WHERE id=$1`, fx.userID, hash); err != nil {
			t.Fatal(err)
		}
	})
}

// disableTwoFactor commits the second-factor removal and auth.ResetCredentialsTx in one transaction, the
// storage-level shape of disable-2fa. It is not a CLI test; TestDisableTwoFactorIntegration in cmd/center runs the
// command handler.
func (fx *tokenResetFixture) disableTwoFactor(t *testing.T) {
	t.Helper()
	if _, err := fx.pool.Exec(fx.ctx, `INSERT INTO user_two_factor(user_id, secret_enc) VALUES ($1, $2)`, fx.userID, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	fx.commitCredentialReset(t, func(tx pgx.Tx) {
		if _, err := tx.Exec(fx.ctx, `DELETE FROM user_two_factor WHERE user_id=$1`, fx.userID); err != nil {
			t.Fatal(err)
		}
	})
}

func (fx *tokenResetFixture) commitCredentialReset(t *testing.T, change func(pgx.Tx)) {
	t.Helper()
	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(fx.ctx) }()
	change(tx)
	if err := auth.ResetCredentialsTx(fx.ctx, tx, fx.userID, "", "operator", ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(fx.ctx); err != nil {
		t.Fatal(err)
	}
}

// beginHeldReset runs auth.ResetCredentialsTx in a transaction that stays open, so the account lock stays held.
// Its cleanup runs before the held request cleanup and the fixture reset; after a commit the rollback is a no-op.
func (fx *tokenResetFixture) beginHeldReset(t *testing.T) (pgx.Tx, int32) {
	t.Helper()
	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rollbackDetached(tx) })
	if err := auth.ResetCredentialsTx(fx.ctx, tx, fx.userID, "", "operator", ""); err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := tx.QueryRow(fx.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, pid
}

// rollbackDetached uses its own bounded context because the test context may already be done during cleanup.
func rollbackDetached(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

func (fx *tokenResetFixture) waitUntilWaitingOn(t *testing.T, held *heldTokenRequest, blocker int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(fx.ctx, 10*time.Second)
	defer cancel()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !fx.blockedBy(t, ctx, blocker) {
		select {
		case <-held.exited:
			t.Fatal("token create finished without waiting on the reset transaction")
		case <-ctx.Done():
			t.Fatal("token create was not observed waiting on the reset transaction")
		case <-poll.C:
		}
	}
}

func (fx *tokenResetFixture) blockedBy(t *testing.T, ctx context.Context, blocker int32) bool {
	t.Helper()
	var waiting bool
	err := fx.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
		WHERE pid <> pg_backend_pid() AND $1::int = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiting)
	if err != nil {
		t.Fatal(err)
	}
	return waiting
}

func refuseHeldAcrossReset(t *testing.T, name string, reset func(*tokenResetFixture, *testing.T)) {
	t.Helper()
	fx := newTokenResetFixture(t)
	held := fx.holdTokenCreate(t, name)
	held.waitUntilBlocked(t)
	reset(fx, t)
	assertRefusedWithoutToken(t, fx, held.finish(t), name)
}

func TestAC1_HeldTokenCreateAcrossCredentialResetIsRefused(t *testing.T) {
	refuseHeldAcrossReset(t, "ac1-held", (*tokenResetFixture).resetOwnerPassword)
}

func TestAC1_TokenCreateWaitsOnUncommittedResetThenIsRefused(t *testing.T) {
	fx := newTokenResetFixture(t)
	held := fx.holdTokenCreate(t, "ac1-serialized")
	held.waitUntilBlocked(t)
	tx, resetPID := fx.beginHeldReset(t)
	held.unblock()
	fx.waitUntilWaitingOn(t, held, resetPID)
	if err := tx.Commit(fx.ctx); err != nil {
		t.Fatal(err)
	}
	assertRefusedWithoutToken(t, fx, held.finish(t), "ac1-serialized")
}

func TestAC2_TokenCreateWithoutResetSucceedsUnchanged(t *testing.T) {
	fx := newTokenResetFixture(t)
	response := fx.createToken(t, "ac2-steady")
	assertTokenCreateUnchanged(t, fx, response, "ac2-steady")
}

func TestAC2_HeldTokenCreateWithoutResetSucceedsUnchanged(t *testing.T) {
	fx := newTokenResetFixture(t)
	held := fx.holdTokenCreate(t, "ac2-held")
	held.waitUntilBlocked(t)
	assertTokenCreateUnchanged(t, fx, held.finish(t), "ac2-held")
}

func TestAC3_CredentialResetPathsRefuseHeldTokenCreate(t *testing.T) {
	t.Run("AC3 API password change", func(t *testing.T) {
		refuseHeldAcrossReset(t, "ac3-password", (*tokenResetFixture).changeOwnerPassword)
	})
	t.Run("AC3 reset-owner-password", func(t *testing.T) {
		refuseHeldAcrossReset(t, "ac3-cli-password", (*tokenResetFixture).resetOwnerPassword)
	})
	t.Run("AC3 disable-2fa", func(t *testing.T) {
		refuseHeldAcrossReset(t, "ac3-disable-2fa", (*tokenResetFixture).disableTwoFactor)
	})
}

func TestAC4_RefusedTokenCreateIsOrdinaryUnauthorized(t *testing.T) {
	fx := newTokenResetFixture(t)
	ordinary := fx.ordinaryUnauthorized(t)
	held := fx.holdTokenCreate(t, "ac4-held")
	held.waitUntilBlocked(t)
	fx.resetOwnerPassword(t)
	assertSameUnauthorized(t, ordinary, held.finish(t))
}

func assertRefusedWithoutToken(t *testing.T, fx *tokenResetFixture, response *httptest.ResponseRecorder, name string) {
	t.Helper()
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("held create status = %d body = %s", response.Code, response.Body.String())
	}
	if strings.Contains(strings.ToLower(response.Body.String()), "reset") {
		t.Fatalf("refusal names a reset: %s", response.Body.String())
	}
	if fx.tokensNamed(t, name) != 0 {
		t.Fatalf("token %s was inserted after the reset", name)
	}
}

type successEnvelope struct {
	Success bool           `json:"success"`
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
	Meta    map[string]any `json:"meta"`
	Errors  any            `json:"errors"`
}

var tokenCreateDataKeys = []string{"createdAt", "expiresAt", "id", "lastUsedAt", "name", "revokedAt", "scope", "token"}

func assertTokenCreateUnchanged(t *testing.T, fx *tokenResetFixture, response *httptest.ResponseRecorder, name string) {
	t.Helper()
	if response.Code != http.StatusCreated || response.Header().Get("Content-Type") != "application/json; charset=utf-8" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create status = %d content-type = %q", response.Code, response.Header().Get("Content-Type"))
	}
	envelope := decodeSuccess(t, response.Body.Bytes())
	assertSuccessEnvelope(t, envelope, name)
	id := fmt.Sprint(envelope.Data["id"])
	if response.Header().Get("Location") != "/api/access-tokens/"+id || fx.tokensNamed(t, name) != 1 {
		t.Fatalf("location=%q tokens=%d", response.Header().Get("Location"), fx.tokensNamed(t, name))
	}
}

func assertSuccessEnvelope(t *testing.T, envelope successEnvelope, name string) {
	t.Helper()
	assertEnvelopeStatus(t, envelope)
	assertEnvelopeData(t, envelope.Data, name)
}

func assertEnvelopeStatus(t *testing.T, envelope successEnvelope) {
	t.Helper()
	if envelope.Success && envelope.Code == http.StatusCreated && envelope.Message == "API token created. Copy it now; it will not be shown again." && envelope.Errors == nil && len(envelope.Meta) == 0 {
		return
	}
	t.Fatalf("envelope success=%t code=%d message=%q meta=%v errors=%v", envelope.Success, envelope.Code, envelope.Message, envelope.Meta, envelope.Errors)
}

func assertEnvelopeData(t *testing.T, data map[string]any, name string) {
	t.Helper()
	token, _ := data["token"].(string)
	if data["name"] != name || data["scope"] != "read" || !strings.HasPrefix(token, "st_at_") {
		t.Fatalf("data = %#v", data)
	}
	assertDataKeys(t, data)
}

func assertDataKeys(t *testing.T, data map[string]any) {
	t.Helper()
	if len(data) != len(tokenCreateDataKeys) {
		t.Fatalf("data keys = %#v", data)
	}
	for _, key := range tokenCreateDataKeys {
		if _, ok := data[key]; !ok {
			t.Fatalf("data keys = %#v", data)
		}
	}
}

func decodeSuccess(t *testing.T, body []byte) successEnvelope {
	t.Helper()
	var envelope successEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope
}

func assertSameUnauthorized(t *testing.T, ordinary, refused *httptest.ResponseRecorder) {
	t.Helper()
	if refused.Code != http.StatusUnauthorized || ordinary.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary=%d refused=%d body=%s", ordinary.Code, refused.Code, refused.Body.String())
	}
	if refused.Header().Get("WWW-Authenticate") != "Session" || refused.Header().Get("WWW-Authenticate") != ordinary.Header().Get("WWW-Authenticate") {
		t.Fatalf("authenticate ordinary=%q refused=%q", ordinary.Header().Get("WWW-Authenticate"), refused.Header().Get("WWW-Authenticate"))
	}
	if strings.Contains(strings.ToLower(refused.Body.String()), "reset") {
		t.Fatalf("refusal names a reset: %s", refused.Body.String())
	}
	assertProblemMatch(t, ordinary.Body.Bytes(), refused.Body.Bytes())
}

func assertProblemMatch(t *testing.T, ordinary, refused []byte) {
	t.Helper()
	left, right := problemOf(t, ordinary), problemOf(t, refused)
	if left.Type != right.Type || left.Title != right.Title || left.Status != right.Status || left.Detail != right.Detail || len(left.Errors) != 0 || len(right.Errors) != 0 {
		t.Fatalf("problem ordinary=%+v refused=%+v", left, right)
	}
}

func problemOf(t *testing.T, body []byte) problemResponse {
	t.Helper()
	var problem problemResponse
	if err := json.Unmarshal(body, &problem); err != nil {
		t.Fatal(err)
	}
	return problem
}
