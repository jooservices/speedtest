//go:build integration

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/testenv"
)

func TestRunConnectsDatabaseAndWiresNodeAPIIntegration(t *testing.T) {
	values, err := godotenv.Read("../../.env")
	if err != nil {
		t.Fatal("a configured worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid worktree test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	// This test asserts WIRING, not speed: it starts the command centre, applies every migration,
	// serves HTTP and exercises the IP history. Ten seconds was enough while the final check ran one
	// stage at a time; since the heavy stages share a machine it is not, and the test failed with
	// "context deadline exceeded" after 19.38 s with nothing wrong. The budgets that judge speed are
	// the performance tests, and they keep theirs; this one only needs a bound that cannot hang a run.
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Log("PASS: command-center startup is checked against the verified Speedtest worktree database")
	if err := (poolPinger{pool: pool}).PingContext(ctx); err != nil {
		t.Fatal("database readiness ping", err)
	}

	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	var locationCalls atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		locationCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "query": strings.TrimPrefix(r.URL.Path, "/"), "countryCode": "ZZ", "city": "Fixture city", "lat": 1, "lon": 2})
	}))
	t.Cleanup(provider.Close)
	t.Setenv("SPEEDTEST_GEO_IPAPI_ENABLED", "true")
	t.Setenv("SPEEDTEST_GEO_IPAPI_URL", provider.URL)
	t.Setenv("SPEEDTEST_GEO_IPINFO_ENABLED", "false")
	for _, name := range []string{"IPWHO", "FREEIPAPI", "GEOJS", "RIPESTAT", "IPAPICO", "IPGEOLOCATION"} {
		t.Setenv("SPEEDTEST_GEO_"+name+"_ENABLED", "false")
	}
	t.Setenv("SPEEDTEST_GEO_CONSENSUS", "false")
	t.Setenv("SPEEDTEST_GEOIP_CITY_DB", t.TempDir()+"/missing-city.mmdb")
	t.Setenv("SPEEDTEST_GEOIP_ASN_DB", t.TempDir()+"/missing-asn.mmdb")
	address := freeTCPAddress(t)
	t.Setenv("SPEEDTEST_HTTP_ADDR", address)
	t.Setenv("SPEEDTEST_UI_DIR", "")
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	runCtx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	runDone := make(chan error, 1)
	go func() { runDone <- runWithDatabase(runCtx, nil, logger, io.Discard) }()
	client := &http.Client{Timeout: 5 * time.Second}
	baseURL := "http://" + address
	deadline := time.Now().Add(3 * time.Second)
	for {
		response, requestErr := client.Get(baseURL + "/readyz")
		if requestErr == nil {
			if response.StatusCode != http.StatusOK {
				_ = response.Body.Close()
				stop()
				t.Fatalf("GET /readyz status = %d, want 200", response.StatusCode)
			}
			_ = response.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("database-backed command center did not start: %v", requestErr)
		}
		select {
		case runErr := <-runDone:
			stop()
			t.Fatalf("run() returned before serving: %v", runErr)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/agent/enroll", strings.NewReader("{"))
	if err != nil {
		stop()
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		stop()
		t.Fatalf("POST /api/agent/enroll status = %d, want 400 from configured API service", response.StatusCode)
	}
	verifyIPHistoryHTTP(t, ctx, pool, client, baseURL)
	if locationCalls.Load() != 2 {
		t.Fatal("expected one fallback lookup for each new public IP", locationCalls.Load())
	}
	client.CloseIdleConnections()
	stop()
	select {
	case runErr := <-runDone:
		if runErr != nil {
			t.Fatalf("run() after cancellation error = %v", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("database-backed command center did not stop after cancellation")
	}
	t.Log("PASS: database readiness and node API service wiring are active in the executable")
}

func TestSeedAndStartupGuardsIntegration(t *testing.T) {
	values, err := godotenv.Read("../../.env")
	if err != nil {
		t.Fatal("worktree configuration required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid worktree test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	t.Setenv("APP_ENV", "test")
	if err = runSeedAdmin(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err = runSeedAdmin(t.Context(), nil, io.Discard); err != nil {
		t.Fatal("seed not idempotent", err)
	}
	if err = runSeedAdmin(t.Context(), []string{"unexpected"}, io.Discard); err == nil {
		t.Fatal("seed args accepted")
	}
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	for _, args := range [][]string{{"--unknown"}, {"unexpected"}, {"--ui-dir", "does-not-exist"}} {
		if err = runWithDatabase(t.Context(), args, logger, io.Discard); err == nil {
			t.Fatal("invalid args accepted", args)
		}
	}
	t.Setenv("SPEEDTEST_GEO_PROVIDER_TIMEOUT", "invalid")
	if err = runWithDatabase(t.Context(), nil, logger, io.Discard); err == nil {
		t.Fatal("invalid geo configuration accepted")
	}
	t.Setenv("SPEEDTEST_GEO_PROVIDER_TIMEOUT", "5s")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err = runWithDatabase(canceled, nil, logger, io.Discard); err == nil {
		t.Fatal("canceled startup succeeded")
	}
	if err = runSeedAdmin(canceled, nil, io.Discard); err == nil {
		t.Fatal("canceled seed succeeded")
	}
	t.Setenv("APP_ENV", "production")
	if err = runSeedAdmin(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("production seed allowed")
	}
	t.Setenv("APP_ENV", "test")
	t.Setenv("SPEEDTEST_DB_NAME", "speedtest")
	if err = runSeedAdmin(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("live seed allowed")
	}
	t.Setenv("SPEEDTEST_DB_PORT", "invalid")
	if err = runSeedAdmin(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("invalid config accepted")
	}
}

// verifyIPHistoryHTTP exercises the real executable wiring, authentication,
// batch replay contract, transaction hook and configured geolocation provider.
func verifyIPHistoryHTTP(t *testing.T, ctx context.Context, pool *pgxpool.Pool, client *http.Client, baseURL string) {
	t.Helper()
	const node = "00000000-0000-4000-8000-000000000035"
	const bearer = "sp_fixture_public_test_credential"
	hash := sha256.Sum256([]byte(bearer))
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'fixture',100,50)`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_credentials(id,node_id,kind,token_hash) VALUES ($1,$1,'bearer',$2)`, node, hex.EncodeToString(hash[:])); err != nil {
		t.Fatal(err)
	}
	body := `{"results":[{"id":"10000000-0000-4000-8000-000000000001","ts":"2026-11-03T10:00:00Z","status":"failed","error":"offline","down":null,"up":null,"ping":null,"jitter":null,"loss":null,"dLat":null,"uLat":null,"serverId":null,"ip":"203.0.113.1","threads":1,"bytesDown":0,"bytesUp":0,"duration":0,"manual":false,"raw":{}}]}`
	post := func(payload, token string, wantStatus int, wantOutcome ...int) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/agent/results", strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != wantStatus {
			data, _ := io.ReadAll(response.Body)
			t.Fatalf("ingestion status=%d want=%d body=%s", response.StatusCode, wantStatus, data)
		}
		if len(wantOutcome) > 0 {
			var wire struct{ Data []agentapi.Outcome }
			if err = json.NewDecoder(response.Body).Decode(&wire); err != nil || len(wire.Data) != len(wantOutcome) {
				t.Fatal("batch outcomes", err, wire)
			}
			for i, status := range wantOutcome {
				if wire.Data[i].Status != status {
					t.Fatal(wire.Data)
				}
			}
		}
	}
	post(body, "invalid", 401)
	post(body, bearer, 207, 201)
	newest := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(body, "000000000001", "000000000003"), "10:00:00Z", "10:10:00Z"), "203.0.113.1", "203.0.113.2")
	post(newest, bearer, 207, 201)
	late := strings.ReplaceAll(strings.ReplaceAll(body, "000000000001", "000000000002"), "10:00:00Z", "10:05:00Z")
	post(late, bearer, 207, 201)
	post(newest, bearer, 207, 200)
	lateUnknown := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(body, "000000000001", "000000000004"), "10:00:00Z", "10:07:00Z"), `"203.0.113.1"`, "null")
	post(lateUnknown, bearer, 207, 201)
	var tests, history, signals, locations int
	if err := pool.QueryRow(ctx, `SELECT (SELECT sum(tests) FROM node_ip_addresses),(SELECT count(*) FROM node_ip_history),(SELECT count(*) FROM ip_change_signals),(SELECT count(*) FROM ip_addresses WHERE looked_up_at IS NOT NULL)`).Scan(&tests, &history, &signals, &locations); err != nil || tests != 3 || history != 2 || signals != 1 || locations != 2 {
		t.Fatal("HTTP IP watch persistence", tests, history, signals, locations, err)
	}
	var unknownStored bool
	if err := pool.QueryRow(ctx, `SELECT ip IS NULL FROM results WHERE id='10000000-0000-4000-8000-000000000004'`).Scan(&unknownStored); err != nil || !unknownStored {
		t.Fatal("late failed NULL-IP result was not stored", err)
	}
	t.Log("PASS: executable HTTP ingestion rejects unauthorized bearer; 201/200 replay outcomes; 3 known-IP samples, 2 history openings/transitions, 1 newest-change signal, 2 cached locations; late known-IP and NULL-IP failures emit no signal")
}

func TestCreateOwnerIntegration(t *testing.T) {
	values, err := godotenv.Read("../../.env")
	if err != nil {
		t.Fatal("worktree configuration required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid worktree test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "Owner@Example.com")
	for _, bad := range []string{"", "password\n", "short\n"} {
		if err := runCreateOwner(t.Context(), nil, strings.NewReader(bad), io.Discard); err == nil {
			t.Fatalf("password %q accepted", bad)
		}
	}
	if err := runCreateOwner(t.Context(), nil, strings.NewReader("a long unique passphrase 42\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	var email string
	if err := pool.QueryRow(t.Context(), `SELECT email FROM users`).Scan(&email); err != nil || email != "owner@example.com" {
		t.Fatal("owner row", email, err)
	}
	if err := runCreateOwner(t.Context(), nil, strings.NewReader("another long passphrase 43\n"), io.Discard); err == nil {
		t.Fatal("a second owner was created")
	}
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "not-an-email")
	if err := runCreateOwner(t.Context(), nil, strings.NewReader("a long unique passphrase 42\n"), io.Discard); err == nil {
		t.Fatal("invalid email accepted")
	}
}

func resetCommandPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	values, err := godotenv.Read("../../.env")
	if err != nil {
		t.Fatal("worktree configuration required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid worktree test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(t.Context(), cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool
}

// Both recovery commands start with three owner sessions, an expiring and a permanent
// token, and another account whose credentials must survive the reset.
func seedResetAccounts(t *testing.T, pool *pgxpool.Pool) (string, string) {
	t.Helper()
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "owner@example.com")
	if err := runCreateOwner(t.Context(), nil, strings.NewReader(rand.Text()+"\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	var ownerID, otherID string
	if err := pool.QueryRow(t.Context(), `SELECT id::text FROM users`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(id,email,password_hash,role)
        VALUES (gen_random_uuid(),'viewer@example.com','fixture-hash','viewer') RETURNING id::text`).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO api_access_tokens(id,user_id,name,scope,token_hash,expires_at) VALUES
        (gen_random_uuid(),$1,'permanent','full',decode(repeat('01',32),'hex'),NULL),
        (gen_random_uuid(),$1,'expiring','full',decode(repeat('02',32),'hex'),now()+interval '1 day'),
        (gen_random_uuid(),$2,'other-account','full',decode(repeat('03',32),'hex'),NULL)`, ownerID, otherID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO sessions(token_hash,user_id,csrf_token_hash,expires_at) VALUES
        ('h',$1,'c',now()+interval '1 hour'),('h2',$1,'c2',now()+interval '1 hour'),
        ('h3',$1,'c3',now()+interval '1 hour'),('other-h',$2,'other-c',now()+interval '1 hour')`, ownerID, otherID); err != nil {
		t.Fatal(err)
	}
	return ownerID, otherID
}

func assertCommandReset(t *testing.T, pool *pgxpool.Pool, ownerID, otherID string) {
	t.Helper()
	t.Run("AC2 no session and no unrevoked token is left for that user", func(t *testing.T) {
		var sessions, tokens, revoked, otherSessions, otherLive int
		err := pool.QueryRow(t.Context(), `SELECT
            (SELECT count(*) FROM sessions WHERE user_id=$1),
            count(*), count(revoked_at),
            (SELECT count(*) FROM sessions WHERE user_id=$2 AND token_hash='other-h'),
            (SELECT count(*) FROM api_access_tokens WHERE user_id=$2 AND revoked_at IS NULL)
            FROM api_access_tokens WHERE user_id=$1`, ownerID, otherID).
			Scan(&sessions, &tokens, &revoked, &otherSessions, &otherLive)
		if err != nil {
			t.Fatal(err)
		}
		if sessions != 0 || tokens != 2 || revoked != 2 {
			t.Fatalf("owner sessions=%d revoked=%d/%d, want no sessions and both tokens preserved and revoked", sessions, revoked, tokens)
		}
		if otherSessions != 1 || otherLive != 1 {
			t.Fatalf("other account sessions=%d active tokens=%d, want one of each", otherSessions, otherLive)
		}
	})
	t.Run("AC4 one audit entry with the counts and no secret", func(t *testing.T) {
		// Exact equality rejects extra digits, duplicate counters and any added secret or digest.
		// Never print the stored audit text, even when the assertion fails.
		const summary = "Credential reset ended sessions=3 and revoked API access tokens=2"
		var entries, matching int
		err := pool.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (
            WHERE target_type='user' AND target_id=$1 AND actor='operator' AND remote=''
            AND credential_id IS NULL AND auth_method='session' AND summary=$2)
            FROM audit_log WHERE action='auth.credentials_reset'`, ownerID, summary).Scan(&entries, &matching)
		if err != nil {
			t.Fatal(err)
		}
		if entries != 1 || matching != 1 {
			t.Fatalf("credential reset audit entries=%d matching=%d, want one safe entry for three sessions and two tokens", entries, matching)
		}
	})
}

func TestResetOwnerPasswordIntegration(t *testing.T) {
	pool := resetCommandPool(t)
	reset := func(input string) error {
		return runResetOwnerPassword(t.Context(), nil, strings.NewReader(input), io.Discard)
	}
	replacement := rand.Text() + "\n"
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "")
	if err := reset(replacement); err == nil {
		t.Fatal("reset worked with no account")
	}
	ownerID, otherID := seedResetAccounts(t, pool)
	var before string
	if err := pool.QueryRow(t.Context(), `SELECT password_hash FROM users WHERE id=$1`, ownerID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "password\n", "short\n"} {
		if err := reset(bad); err == nil {
			t.Fatal("invalid password accepted")
		}
	}
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "nobody@example.com")
	if err := reset(replacement); err == nil {
		t.Fatal("unknown account accepted")
	}
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "owner@example.com")
	if err := reset(replacement); err != nil {
		t.Fatal(err)
	}
	var after string
	if err := pool.QueryRow(t.Context(), `SELECT password_hash FROM users WHERE id=$1`, ownerID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatal("owner password was not changed")
	}
	assertCommandReset(t, pool, ownerID, otherID)
	if err := runResetOwnerPassword(t.Context(), []string{"x"}, strings.NewReader(replacement), io.Discard); err == nil {
		t.Fatal("arguments accepted")
	}
}

func TestDisableTwoFactorIntegration(t *testing.T) {
	pool := resetCommandPool(t)
	if err := runDisableTwoFactor(t.Context(), []string{"x"}, io.Discard); err == nil {
		t.Fatal("arguments accepted")
	}
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "")
	if err := runDisableTwoFactor(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("worked with no account")
	}
	ownerID, otherID := seedResetAccounts(t, pool)
	if _, err := pool.Exec(t.Context(), `INSERT INTO user_two_factor(user_id, secret_enc, enabled)
        VALUES ($1, 'x', true)`, ownerID); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "nobody@example.com")
	if err := runDisableTwoFactor(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("unknown account accepted")
	}
	var out strings.Builder
	t.Setenv("SPEEDTEST_OWNER_EMAIL", "owner@example.com")
	if err := runDisableTwoFactor(t.Context(), nil, &out); err != nil || !strings.Contains(out.String(), "removed") {
		t.Fatal("disable-2fa did not confirm removal")
	}
	var ownerFactors int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM user_two_factor WHERE user_id=$1`, ownerID).Scan(&ownerFactors); err != nil {
		t.Fatal(err)
	}
	if ownerFactors != 0 {
		t.Fatalf("owner factors=%d, want none", ownerFactors)
	}
	assertCommandReset(t, pool, ownerID, otherID)
	if err := runDisableTwoFactor(t.Context(), nil, io.Discard); err != nil {
		t.Fatalf("idempotent disable: %v", err)
	}
	t.Setenv("SPEEDTEST_DB_PORT", "1")
	if err := runDisableTwoFactor(t.Context(), nil, io.Discard); err == nil {
		t.Fatal("an unreachable database must fail")
	}
}
