//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/auth"
)

const (
	stagingPasswordEnv = "STAGING_OWNER_PASSWORD"
	stagingEmailEnv    = "STAGING_OWNER_EMAIL"
)

// Fixed phase labels for TestAC2ConfiguredSignInAfterFirstReadinessIntegration. On failure the test logs exactly
// one phaseMarker line naming the first failed phase; scripts/integration-report.py accepts only these values.
const (
	phaseMarker           = "integration-phase failed="
	phaseSeed             = "seed"
	phaseReadiness        = "readiness"
	phaseBootstrap        = "bootstrap"
	phaseDefaultRejection = "default-rejection"
	phaseConfiguredSignIn = "configured-signin"
	phaseShutdown         = "shutdown"
	phaseShutdownTimeout  = "shutdown-timeout"
	phaseShutdownError    = "shutdown-error"
	phaseOutputCheck      = "output-check"
	phaseCleanup          = "cleanup"
)

// phaseT is the part of testing.TB the phase tracker uses, so a fake can drive it in isolation.
type phaseT interface {
	Cleanup(func())
	Failed() bool
	Log(args ...any)
}

// phaseTracker remembers the first phase in which the test failed. It logs one fixed marker, from cleanup,
// only when the test failed, so a passing run never carries a phase. A nil tracker is a no-op.
type phaseTracker struct {
	t       phaseT
	current string
	failed  string
}

// trackPhases registers the marker cleanup first, so it runs after every later cleanup (such as fixture
// shutdown) and still sees failures from t.Fatal exits, including those inside doHTTP.
func trackPhases(t phaseT) *phaseTracker {
	p := &phaseTracker{t: t}
	t.Cleanup(p.report)
	return p
}

// enter starts phase and returns the previous one. A failure seen on entry stays with the phase it happened in.
func (p *phaseTracker) enter(phase string) string {
	if p == nil {
		return ""
	}
	if p.failed == "" && p.t.Failed() {
		p.failed = p.current
	}
	previous := p.current
	p.current = phase
	return previous
}

// report logs the marker for a failed test only. It never logs on success or without a known phase.
func (p *phaseTracker) report() {
	if !p.t.Failed() {
		return
	}
	if p.failed == "" {
		p.failed = p.current
	}
	if p.failed != "" {
		p.t.Log(phaseMarker + p.failed)
	}
}

// fixtureOwnerPassword derives a strong credential that exists only for this test run.
func fixtureOwnerPassword(t *testing.T) string {
	t.Helper()
	password := rand.Text() + "-" + strings.ToLower(rand.Text())
	if password == auth.DefaultAdminPassword {
		t.Fatal("fixture credential collided with the built-in default")
	}
	return password
}

// syntheticAppKey generates a throwaway application key so no real key is embedded or reused.
func syntheticAppKey(t *testing.T) string {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal("generate synthetic app key")
	}
	return "base64:" + base64.StdEncoding.EncodeToString(key)
}

func runStagingSeed(t *testing.T, password string) string {
	t.Helper()
	// Pin the matching owner email so an inherited environment cannot change the outcome.
	t.Setenv(stagingEmailEnv, auth.DefaultAdminEmail)
	t.Setenv(stagingPasswordEnv, password)
	var out bytes.Buffer
	if err := runSeedAdmin(t.Context(), []string{"--password-env", stagingPasswordEnv}, &out); err != nil {
		t.Fatal("staging seed failed:", err)
	}
	return out.String()
}

func storedOwnerHash(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.FindUserByEmail(t.Context(), auth.DefaultAdminEmail)
	if err != nil {
		t.Fatal("synthetic owner missing")
	}
	return user.PasswordHash
}

// seedFixtureUserHash plants a synthetic pre-existing user directly in the disposable test database.
func seedFixtureUserHash(t *testing.T, pool *pgxpool.Pool, email, password string) string {
	t.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		t.Fatal("fixture hash rejected")
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SeedAdmin(t.Context(), email, hash); err != nil {
		t.Fatal("seed synthetic user")
	}
	return hash
}

// plantFixtureSession inserts a synthetic session for an existing fixture user and returns its token hash.
func plantFixtureSession(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	user, err := store.FindUserByEmail(t.Context(), email)
	if err != nil {
		t.Fatal("synthetic user missing")
	}
	token := rand.Text()
	if err := store.CreateSession(t.Context(), token, &user.ID, rand.Text(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal("plant synthetic session")
	}
	return token
}

func sessionExists(t *testing.T, pool *pgxpool.Pool, token string) bool {
	t.Helper()
	var count int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM sessions WHERE token_hash=$1`, token).Scan(&count); err != nil {
		t.Fatal("count synthetic sessions")
	}
	return count == 1
}

func assertSecretsAbsent(t *testing.T, label, captured string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(captured, secret) {
			t.Fatalf("%s contains credential material", label)
		}
	}
}

type fixtureCenter struct {
	base        string
	client      *http.Client
	readyAfter  time.Duration
	readyStatus int
	stop        func() string
	// outcome reports stop's result once it ran: "", phaseShutdownError or phaseShutdownTimeout.
	outcome func() string
	// phases, when set, attributes signIn's session bootstrap to phaseBootstrap.
	phases *phaseTracker
}

// startFixtureCenter serves the command centre in-process on a loopback ephemeral port with external providers disabled.
func startFixtureCenter(t *testing.T) fixtureCenter {
	t.Helper()
	for _, name := range []string{"IPAPI", "IPINFO", "IPWHO", "FREEIPAPI", "GEOJS", "RIPESTAT", "IPAPICO", "IPGEOLOCATION"} {
		t.Setenv("SPEEDTEST_GEO_"+name+"_ENABLED", "false")
	}
	t.Setenv("SPEEDTEST_GEO_CONSENSUS", "false")
	t.Setenv("SPEEDTEST_GEOIP_CITY_DB", t.TempDir()+"/missing-city.mmdb")
	t.Setenv("SPEEDTEST_GEOIP_ASN_DB", t.TempDir()+"/missing-asn.mmdb")
	address := freeTCPAddress(t)
	t.Setenv("SPEEDTEST_HTTP_ADDR", address)
	t.Setenv("SPEEDTEST_UI_DIR", "")
	// Same test-safe startup preconditions as the notification end-to-end test.
	t.Setenv("APP_ENV", "test")
	t.Setenv("APP_KEY", syntheticAppKey(t))
	t.Setenv("SPEEDTEST_PUBLIC_URL", "")
	t.Setenv("SPEEDTEST_RELEASE_DIR", "")
	t.Setenv("SPEEDTEST_GEO_DBIP_AUTO_UPDATE", "false")

	// Written by the run goroutine and anything it leaves running; out serializes every write and read.
	var logs, stderr bytes.Buffer
	var out syncOutput
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	started := time.Now()
	go func() {
		done <- runWithDatabase(ctx, nil, slog.New(slog.NewJSONHandler(out.writer(&logs), nil)), out.writer(&stderr))
	}()

	var once sync.Once
	var captured, outcome string
	stop := func() string {
		once.Do(func() {
			switch outcome = awaitShutdown(cancel, done, fixtureShutdownWait); outcome {
			case phaseShutdownError:
				t.Error("center shutdown returned an error")
			case phaseShutdownTimeout:
				t.Error("center shutdown timeout")
			}
			if outcome != phaseShutdownTimeout {
				captured = out.String(&logs, &stderr)
			}
		})
		return captured
	}
	t.Cleanup(func() { stop() })

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 3 * time.Second}
	base := "http://" + address
	deadline := time.Now().Add(10 * time.Second)
	for {
		response, err := client.Get(base + "/readyz")
		if err == nil {
			status := response.StatusCode
			_ = response.Body.Close()
			if status == http.StatusOK {
				return fixtureCenter{base: base, client: client, readyAfter: time.Since(started), readyStatus: status, stop: stop, outcome: func() string { return outcome }}
			}
		}
		select {
		case runErr := <-done:
			done <- runErr
			t.Fatalf("center returned before serving: %v", runErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("center did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// signInResult carries only safe diagnostics: the status code and the problem type, never the raw body.
type signInResult struct {
	status      int
	problemType string
}

// signIn performs the only authentication attempt, against the in-process fixture centre.
func (c fixtureCenter) signIn(t *testing.T, password string) signInResult {
	t.Helper()
	// The bootstrap step has its own phase; the caller's phase resumes for the sign-in request.
	resume := c.phases.enter(phaseBootstrap)
	meRequest, err := http.NewRequest(http.MethodGet, c.base+"/api/auth/me", nil)
	if err != nil {
		t.Fatal("build session bootstrap request")
	}
	me := doHTTP(t, c.client, meRequest, httpOperation(http.MethodGet, "/api/auth/me"))
	var envelope struct {
		Data struct {
			CSRFToken string `json:"csrfToken"`
		} `json:"data"`
	}
	decodeErr := json.NewDecoder(me.Body).Decode(&envelope)
	_ = me.Body.Close()
	if decodeErr != nil || envelope.Data.CSRFToken == "" {
		t.Fatal("session bootstrap returned no CSRF token")
	}
	c.phases.enter(resume)
	body, err := json.Marshal(map[string]string{"email": auth.DefaultAdminEmail, "password": password})
	if err != nil {
		t.Fatal("encode sign-in body")
	}
	request, err := http.NewRequest(http.MethodPost, c.base+"/api/auth/login", bytes.NewReader(body))
	if err != nil {
		t.Fatal("build sign-in request")
	}
	request.Header.Set("Origin", c.base)
	request.Header.Set("X-CSRF-Token", envelope.Data.CSRFToken)
	request.Header.Set("Content-Type", "application/json")
	response := doHTTP(t, c.client, request, httpOperation(http.MethodPost, "/api/auth/login"))
	defer func() { _ = response.Body.Close() }()
	var problem struct {
		Type string `json:"type"`
	}
	if response.StatusCode != http.StatusOK {
		_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&problem)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return signInResult{status: response.StatusCode, problemType: problem.Type}
}

// assertDefaultRejected proves, at first readiness of the isolated fixture, that the built-in credential cannot sign in.
func (c fixtureCenter) assertDefaultRejected(t *testing.T) int {
	t.Helper()
	return c.assertDefaultStatus(t, func(status int) bool { return status/100 == 4 }, "4xx")
}

// assertDefaultUnauthorized narrows assertDefaultRejected to 401, so a CSRF, origin or rate-limit 4xx
// cannot pass as a credential rejection.
func (c fixtureCenter) assertDefaultUnauthorized(t *testing.T) int {
	t.Helper()
	return c.assertDefaultStatus(t, func(status int) bool { return status == http.StatusUnauthorized }, "401")
}

func (c fixtureCenter) assertDefaultStatus(t *testing.T, accept func(int) bool, want string) int {
	t.Helper()
	result := c.signIn(t, auth.DefaultAdminPassword)
	if !accept(result.status) {
		t.Fatalf("default sign-in path=/api/auth/login status=%d problem_type=%q, want %s", result.status, result.problemType, want)
	}
	return result.status
}

func TestAC1StagingSeedNeverStoresDefaultBeforeListenerIntegration(t *testing.T) {
	if _, err := stagingPasswordHash(auth.DefaultAdminPassword); err == nil {
		t.Fatal("built-in default accepted as staging credential")
	}
	pool := resetCommandPool(t)
	password := fixtureOwnerPassword(t)
	output := runStagingSeed(t, password)

	// No listener exists in this test: the stored owner must already be safe.
	hash := storedOwnerHash(t, pool)
	if auth.VerifyPassword(auth.DefaultAdminPassword, hash) {
		t.Fatal("stored owner accepts the built-in default")
	}
	if !auth.VerifyPassword(password, hash) {
		t.Fatal("stored owner rejects the configured credential")
	}
	assertSecretsAbsent(t, "seed output", output, password, auth.DefaultAdminPassword, hash)
	t.Log("evidence: seed=ok listener=not_started default_rejected=true configured_accepted=true")
}

func TestStagingSeedRejectsConflictingOwnerEmailIntegration(t *testing.T) {
	pool := resetCommandPool(t)
	conflicting := "staging-owner@example.invalid"
	if strings.EqualFold(conflicting, auth.DefaultAdminEmail) {
		t.Fatal("synthetic conflicting email matches the documented default")
	}
	countUsers := func() int {
		var count int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM users`).Scan(&count); err != nil {
			t.Fatal("count users")
		}
		return count
	}
	before := countUsers()
	password := fixtureOwnerPassword(t)
	t.Setenv(stagingPasswordEnv, password)
	for _, email := range []string{conflicting, " " + strings.ToUpper(conflicting) + "\t", ""} {
		t.Setenv(stagingEmailEnv, email)
		var out bytes.Buffer
		err := runSeedAdmin(t.Context(), []string{"--password-env", stagingPasswordEnv}, &out)
		if err == nil {
			t.Fatal("conflicting staging owner email accepted")
		}
		if out.Len() != 0 {
			t.Fatal("refused seed wrote output")
		}
		assertSecretsAbsent(t, "seed error", err.Error(), password, conflicting, strings.ToUpper(conflicting), auth.DefaultAdminEmail)
	}
	if countUsers() != before {
		t.Fatal("refused seed created an account")
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FindUserByEmail(t.Context(), auth.DefaultAdminEmail); err == nil {
		t.Fatal("refused seed created the default administrator")
	}
	t.Log("evidence: conflicting_email_refused=true users_unchanged=true default_absent=true")
}

func TestAC2ConfiguredSignInAfterFirstReadinessIntegration(t *testing.T) {
	phases := trackPhases(t)
	phases.enter(phaseSeed)
	pool := resetCommandPool(t)
	password := fixtureOwnerPassword(t)
	seedOutput := runStagingSeed(t, password)
	hash := storedOwnerHash(t, pool)
	if auth.VerifyPassword(auth.DefaultAdminPassword, hash) {
		t.Fatal("stored owner accepts the built-in default before startup")
	}
	assertSecretsAbsent(t, "seed output", seedOutput, password, auth.DefaultAdminPassword, hash)

	phases.enter(phaseReadiness)
	center := startFixtureCenter(t)
	center.phases = phases
	phases.enter(phaseDefaultRejection)
	defaultStatus := center.assertDefaultUnauthorized(t)
	phases.enter(phaseConfiguredSignIn)
	signInStart := time.Now()
	result := center.signIn(t, password)
	status := result.status
	signInAfter := time.Since(signInStart)
	if status != http.StatusOK {
		t.Fatalf("configured sign-in path=/api/auth/login status=%d problem_type=%q, want 200", status, result.problemType)
	}

	phases.enter(phaseShutdown)
	startupOutput := center.stop()
	phases.stick(center.outcome())
	phases.enter(phaseOutputCheck)
	assertSecretsAbsent(t, "startup output", startupOutput, password, auth.DefaultAdminPassword, hash)
	phases.enter(phaseCleanup)
	t.Logf("evidence: ready_status=%d ready_after=%s default_status=%d signin_status=%d signin_after=%s", center.readyStatus, center.readyAfter.Round(time.Millisecond), defaultStatus, status, signInAfter.Round(time.Millisecond))
}

// plantLegacyDefaultOwner plants the legacy owner with the real default seed command, not through the new password policy, and gives it a session.
func plantLegacyDefaultOwner(t *testing.T, pool *pgxpool.Pool) (hash, session string) {
	t.Helper()
	if err := runSeedAdmin(t.Context(), nil, io.Discard); err != nil {
		t.Fatal("legacy default seed failed")
	}
	hash = storedOwnerHash(t, pool)
	if !auth.VerifyPassword(auth.DefaultAdminPassword, hash) {
		t.Fatal("legacy fixture does not hold the built-in default")
	}
	return hash, plantFixtureSession(t, pool, auth.DefaultAdminEmail)
}

// assertLegacyOwnerSecured proves the staging seed replaced the legacy default credential and revoked the legacy session.
func assertLegacyOwnerSecured(t *testing.T, pool *pgxpool.Pool, legacyHash, legacySession, password string) string {
	t.Helper()
	secured := storedOwnerHash(t, pool)
	if secured == legacyHash || auth.VerifyPassword(auth.DefaultAdminPassword, secured) || !auth.VerifyPassword(password, secured) {
		t.Fatal("legacy owner was not secured")
	}
	if sessionExists(t, pool, legacySession) {
		t.Fatal("legacy owner session survived the credential upgrade")
	}
	return secured
}

// assertBystanderUntouched proves the credential upgrade left an unrelated synthetic account and its session intact.
func assertBystanderUntouched(t *testing.T, pool *pgxpool.Pool, email, hash, session string) {
	t.Helper()
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	bystander, err := store.FindUserByEmail(t.Context(), email)
	if err != nil || bystander.PasswordHash != hash || !sessionExists(t, pool, session) {
		t.Fatal("credential upgrade affected an unrelated account")
	}
}

// restartKeepsSecuredOwner reruns the staging seed and proves the secured owner hash and its session survive; it returns the seed output.
func restartKeepsSecuredOwner(t *testing.T, pool *pgxpool.Pool, secured, password string) string {
	t.Helper()
	securedSession := plantFixtureSession(t, pool, auth.DefaultAdminEmail)
	output := runStagingSeed(t, password)
	if storedOwnerHash(t, pool) != secured || !sessionExists(t, pool, securedSession) {
		t.Fatal("restart rewrote the secured owner or revoked its session")
	}
	return output
}

func TestAC3StagingSeedRestartPreservesSecuredOwnerIntegration(t *testing.T) {
	t.Run("clean start then restart keeps the seeded hash", func(t *testing.T) {
		pool := resetCommandPool(t)
		password := fixtureOwnerPassword(t)
		output := runStagingSeed(t, password)
		first := storedOwnerHash(t, pool)
		output += runStagingSeed(t, password)
		if storedOwnerHash(t, pool) != first {
			t.Fatal("restart rewrote the seeded owner")
		}
		assertSecretsAbsent(t, "seed output", output, password, auth.DefaultAdminPassword, first)
		t.Log("evidence: clean_start=ok restart=ok hash_unchanged=true")
	})

	t.Run("legacy default owner is secured and survives restart", func(t *testing.T) {
		pool := resetCommandPool(t)
		legacyHash, legacySession := plantLegacyDefaultOwner(t, pool)
		bystanderEmail := "bystander@fixture.invalid"
		bystanderHash := seedFixtureUserHash(t, pool, bystanderEmail, fixtureOwnerPassword(t))
		bystanderSession := plantFixtureSession(t, pool, bystanderEmail)
		password := fixtureOwnerPassword(t)
		output := runStagingSeed(t, password)
		secured := assertLegacyOwnerSecured(t, pool, legacyHash, legacySession, password)
		assertBystanderUntouched(t, pool, bystanderEmail, bystanderHash, bystanderSession)
		output += restartKeepsSecuredOwner(t, pool, secured, password)

		center := startFixtureCenter(t)
		defaultStatus := center.assertDefaultRejected(t)
		result := center.signIn(t, password)
		status := result.status
		startupOutput := center.stop()
		if status != http.StatusOK {
			t.Fatalf("configured sign-in after restart path=/api/auth/login status=%d problem_type=%q, want 200", status, result.problemType)
		}
		for label, captured := range map[string]string{"seed output": output, "startup output": startupOutput} {
			assertSecretsAbsent(t, label, captured, password, auth.DefaultAdminPassword, legacyHash, secured)
		}
		t.Logf("evidence: legacy_secured=true legacy_session_revoked=true bystander_untouched=true restart=ok ready_status=%d ready_after=%s default_status=%d signin_status=%d", center.readyStatus, center.readyAfter.Round(time.Millisecond), defaultStatus, status)
	})

	t.Run("custom owner credential is never overwritten", func(t *testing.T) {
		pool := resetCommandPool(t)
		custom := fixtureOwnerPassword(t)
		customHash := seedFixtureUserHash(t, pool, auth.DefaultAdminEmail, custom)
		staging := fixtureOwnerPassword(t)
		output := runStagingSeed(t, staging)
		output += runStagingSeed(t, staging)
		stored := storedOwnerHash(t, pool)
		if stored != customHash || !auth.VerifyPassword(custom, stored) || auth.VerifyPassword(staging, stored) {
			t.Fatal("custom owner credential was overwritten")
		}
		assertSecretsAbsent(t, "seed output", output, custom, staging, auth.DefaultAdminPassword, customHash)
		t.Log("evidence: custom_preserved=true restart=ok")
	})
}
