//go:build integration

package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/shared/testenv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/shared/config"
)

func openIntegrationPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	values, err := godotenv.Read(filepath.Join("..", "..", "..", ".env"))
	if err != nil {
		t.Fatal("a configured worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Log("PASS: connected database is the configured non-live Speedtest worktree database")
	return pool, ctx
}

func TestEnrollmentCredentialLifecycleIntegration(t *testing.T) {
	pool, ctx := openIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	service := NewService(pool, bytes.Repeat([]byte{0x6c}, 32))
	input := Input{Name: "integration-edge", ExpectedDown: 300, ExpectedUp: 100, Enabled: true, Threads: 4}

	created, replay, err := service.CreateNode(ctx, input, "owner:test-user", "create-key-1")
	if err != nil || replay {
		t.Fatalf("CreateNode() = %s, %t, %v", created, replay, err)
	}
	var issued struct {
		Node struct {
			ID       string `json:"id"`
			Interval int    `json:"interval"`
			Offset   int    `json:"offset"`
		} `json:"node"`
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := json.Unmarshal(created, &issued); err != nil {
		t.Fatal(err)
	}
	if !validUUID(issued.Node.ID) || !strings.HasPrefix(issued.Token, "enr_") {
		t.Fatalf("invalid issuance response: %s", created)
	}
	var interval, offset int
	var engineInterval, engineOffset int
	if err := pool.QueryRow(ctx, `SELECT s.interval_minutes,s.offset_minutes,e.interval_minutes,e.offset_minutes
FROM schedules s JOIN engine_schedules e ON e.node_id=s.node_id AND e.engine='ookla'
WHERE s.node_id=$1`, issued.Node.ID).Scan(&interval, &offset, &engineInterval, &engineOffset); err != nil ||
		interval != 60 || offset != 0 || engineInterval != 60 || engineOffset != 0 {
		t.Fatalf("new node schedules = Ookla %d:%d and engine %d:%d, want both 60:0: %v", interval, offset, engineInterval, engineOffset, err)
	}
	if issued.Node.Interval != interval || issued.Node.Offset != offset {
		t.Fatalf("create response schedule = %d:%d, stored schedule = %d:%d", issued.Node.Interval, issued.Node.Offset, interval, offset)
	}
	if issued.ExpiresAt.Before(time.Now().Add(23*time.Hour)) || issued.ExpiresAt.After(time.Now().Add(25*time.Hour)) {
		t.Fatalf("enrollment expiry = %s, want 24 hours", issued.ExpiresAt)
	}
	var storedHash string
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM node_credentials WHERE node_id=$1 AND kind='enrollment'`, issued.Node.ID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash != testHash(issued.Token) || storedHash == issued.Token {
		t.Fatal("enrollment token was not stored as a hash")
	}

	replayed, wasReplay, err := service.CreateNode(ctx, input, "owner:test-user", "create-key-1")
	if err != nil || !wasReplay || !bytes.Equal(created, replayed) {
		t.Fatalf("idempotent replay = %s, %t, %v", replayed, wasReplay, err)
	}
	changed := input
	changed.ExpectedDown++
	if _, _, err := service.CreateNode(ctx, changed, "owner:test-user", "create-key-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("same key with different body error = %v", err)
	}
	var replayCiphertext []byte
	if err := pool.QueryRow(ctx, `SELECT response_ciphertext FROM api_idempotency WHERE principal=$1 AND key_hash=$2`, "owner:test-user", testHash("create-key-1")).Scan(&replayCiphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(replayCiphertext, []byte(issued.Token)) {
		t.Fatal("idempotency replay stored the enrollment token in plaintext")
	}

	type enrollmentResult struct {
		value map[string]any
		err   error
	}
	start := make(chan struct{})
	results := make(chan enrollmentResult, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			value, enrollErr := service.Enroll(ctx, issued.Token, input.Name, "edge-host", "speedtest-agent/1.0")
			results <- enrollmentResult{value: value, err: enrollErr}
		}()
	}
	close(start)
	var enrolled map[string]any
	successes := 0
	for i := 0; i < 2; i++ {
		result := <-results
		if result.err == nil {
			successes++
			enrolled = result.value
		} else if !errors.Is(result.err, ErrInvalidToken) {
			t.Fatalf("concurrent Enroll() error = %v, want invalid-token loser", result.err)
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent token consumers succeeded %d times, want exactly once", successes)
	}
	if enrolled["nodeId"] != issued.Node.ID {
		t.Fatalf("enrolled node ID = %v", enrolled["nodeId"])
	}
	credential, ok := enrolled["credential"].(string)
	if !ok || !strings.HasPrefix(credential, "sp_") {
		t.Fatalf("enrolled credential = %v", enrolled["credential"])
	}
	if _, err := service.Enroll(ctx, issued.Token, input.Name, "", "speedtest-agent/1.0"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("token reuse error = %v", err)
	}
	if _, err := service.Enroll(ctx, "wrong-token", input.Name, "", "speedtest-agent/1.0"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("wrong token error = %v", err)
	}
	if _, err := service.AuthenticateAgent(ctx, "wrong-credential"); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("wrong credential error = %v", err)
	}
	if nodeID, err := service.AuthenticateAgent(ctx, credential); err != nil || nodeID != issued.Node.ID {
		t.Fatalf("AuthenticateAgent() = %q, %v", nodeID, err)
	}
	var bearerHash string
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM node_credentials WHERE node_id=$1 AND kind='bearer'`, issued.Node.ID).Scan(&bearerHash); err != nil {
		t.Fatal(err)
	}
	if bearerHash != testHash(credential) || bearerHash == credential {
		t.Fatal("bearer credential was not stored as a hash")
	}

	rotated, replay, err := service.RotateCredential(ctx, issued.Node.ID, "owner:test-user", "rotate-key-1")
	if err != nil || replay {
		t.Fatalf("RotateCredential() = %s, %t, %v", rotated, replay, err)
	}
	var newCredential struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(rotated, &newCredential); err != nil {
		t.Fatal(err)
	}
	if _, err := service.AuthenticateAgent(ctx, credential); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("old credential after rotation error = %v", err)
	}
	if nodeID, err := service.AuthenticateAgent(ctx, newCredential.Credential); err != nil || nodeID != issued.Node.ID {
		t.Fatalf("new credential auth = %q, %v", nodeID, err)
	}
	rotatedAgain, replay, err := service.RotateCredential(ctx, issued.Node.ID, "owner:test-user", "rotate-key-1")
	if err != nil || !replay || !bytes.Equal(rotated, rotatedAgain) {
		t.Fatalf("credential replay = %s, %t, %v", rotatedAgain, replay, err)
	}
	if err := service.RevokeCredential(ctx, issued.Node.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.RevokeCredential(ctx, issued.Node.ID); err != nil {
		t.Fatalf("repeated revoke error = %v", err)
	}
	if _, err := service.AuthenticateAgent(ctx, newCredential.Credential); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("revoked credential auth error = %v", err)
	}
	if err := service.RevokeCredential(ctx, "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("malformed node ID error = %v", err)
	}
	if err := service.RevokeCredential(ctx, "00000000-0000-4000-8000-000000000099"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing node error = %v", err)
	}

	second := input
	second.Name = "expiry-edge"
	secondIssued, _, err := service.CreateNode(ctx, second, "owner:test-user", "create-key-2")
	if err != nil {
		t.Fatal(err)
	}
	var expiring struct {
		Node struct {
			ID string `json:"id"`
		} `json:"node"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(secondIssued, &expiring); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE node_credentials SET created_at=now()-interval '25 hours',expires_at=now()-interval '1 second' WHERE node_id=$1 AND kind='enrollment'`, expiring.Node.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Enroll(ctx, expiring.Token, second.Name, "", "agent"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expired token error = %v", err)
	}

	third := input
	third.Name = "wrong-name-edge"
	thirdIssued, _, err := service.CreateNode(ctx, third, "owner:test-user", "create-key-3")
	if err != nil {
		t.Fatal(err)
	}
	var wrongName struct {
		Node struct {
			ID string `json:"id"`
		} `json:"node"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(thirdIssued, &wrongName); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Enroll(ctx, wrongName.Token, "another-name", "", "agent"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("wrong node name error = %v", err)
	}
	if _, err := service.Enroll(ctx, wrongName.Token, third.Name, "", "agent"); err != nil {
		t.Fatalf("token was consumed by wrong name attempt: %v", err)
	}

	keyData, replay, err := service.RotateEnrollmentKey(ctx, "owner:test-user", "settings-key-1")
	if err != nil || replay {
		t.Fatalf("RotateEnrollmentKey() = %s, %t, %v", keyData, replay, err)
	}
	var keyResponse struct {
		EnrollToken string `json:"enrollToken"`
	}
	if err := json.Unmarshal(keyData, &keyResponse); err != nil {
		t.Fatal(err)
	}
	principal, err := service.ValidateEnrollmentKey(ctx, keyResponse.EnrollToken)
	if err != nil || principal == "" {
		t.Fatalf("ValidateEnrollmentKey() = %q, %v", principal, err)
	}
	var storedKeyHash string
	if err := pool.QueryRow(ctx, `SELECT encode(secret_ciphertext,'hex') FROM settings WHERE key='enrollment_key'`).Scan(&storedKeyHash); err != nil {
		t.Fatal(err)
	}
	if storedKeyHash != testHash(keyResponse.EnrollToken) || storedKeyHash == keyResponse.EnrollToken {
		t.Fatal("Settings enrollment key was not stored as a hash")
	}
	keyReplay, replay, err := service.RotateEnrollmentKey(ctx, "owner:test-user", "settings-key-1")
	if err != nil || !replay || !bytes.Equal(keyData, keyReplay) {
		t.Fatalf("enrollment-key replay = %s, %t, %v", keyReplay, replay, err)
	}
	bootstrapInput := input
	bootstrapInput.Name = "bootstrap-edge"
	bootstrap, replay, err := service.CreateNode(ctx, bootstrapInput, principal, "bootstrap-create-1")
	if err != nil || replay {
		t.Fatalf("bootstrap token create = %s, %t, %v", bootstrap, replay, err)
	}
	if _, err := service.ValidateEnrollmentKey(ctx, "old-settings-key"); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("wrong Settings key error = %v", err)
	}

	if _, _, err := service.CreateNode(ctx, input, "owner:test-user", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("missing idempotency key error = %v", err)
	}
	if _, _, err := NewService(pool, nil).CreateNode(ctx, input, "owner:test-user", "no-app-key"); !errors.Is(err, ErrCryptoKeyUnset) {
		t.Fatalf("missing APP_KEY error = %v", err)
	}
	t.Log("PASS: enrollment reuse/expiry/name binding, hashed storage, credential rotation/revocation, Settings bootstrap key and encrypted idempotent replay")
}

func TestCreateNodeResponseUsesInsertedScheduleDefaultIntegration(t *testing.T) {
	pool, ctx := openIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	if _, err := pool.Exec(ctx, `ALTER TABLE schedules ALTER COLUMN interval_minutes SET DEFAULT 30`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `ALTER TABLE schedules ALTER COLUMN interval_minutes SET DEFAULT 60`); err != nil {
			t.Errorf("restore schedules default: %v", err)
		}
	})

	service := NewService(pool, bytes.Repeat([]byte{0x6c}, 32))
	created, replay, err := service.CreateNode(ctx, Input{Name: "rollback-default", ExpectedDown: 300, ExpectedUp: 100, Threads: 4}, "owner:test-user", "rollback-default-create")
	if err != nil || replay {
		t.Fatalf("CreateNode() = %s, %t, %v", created, replay, err)
	}
	var response struct {
		Node struct {
			ID       string `json:"id"`
			Interval int    `json:"interval"`
			Offset   int    `json:"offset"`
		} `json:"node"`
	}
	if err := json.Unmarshal(created, &response); err != nil {
		t.Fatal(err)
	}
	var legacyInterval, legacyOffset, engineInterval, engineOffset int
	if err := pool.QueryRow(ctx, `SELECT s.interval_minutes,s.offset_minutes,e.interval_minutes,e.offset_minutes
FROM schedules s JOIN engine_schedules e ON e.node_id=s.node_id AND e.engine='ookla'
WHERE s.node_id=$1`, response.Node.ID).Scan(&legacyInterval, &legacyOffset, &engineInterval, &engineOffset); err != nil {
		t.Fatal(err)
	}
	if response.Node.Interval != 30 || response.Node.Offset != 0 || legacyInterval != 30 || legacyOffset != 0 || engineInterval != 30 || engineOffset != 0 {
		t.Fatalf("create response schedule %d:%d; stored schedules %d:%d and %d:%d; want all 30:0", response.Node.Interval, response.Node.Offset, legacyInterval, legacyOffset, engineInterval, engineOffset)
	}
}

func TestCreateNodePersistsISPPlanSpeedProvenanceIntegration(t *testing.T) {
	pool, ctx := openIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	const ispID = "31000000-0000-4000-8000-000000000001"
	const planID = "32000000-0000-4000-8000-000000000001"
	if _, err := pool.Exec(ctx, `INSERT INTO isps(id,asn,organisation,name) VALUES ($1,64530,'Plan Creation ISP','Plan Creation ISP')`, ispID); err != nil {
		t.Fatal("seed plan ISP:", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO isp_plans(id,isp_id,name,advertised_down_mbps,advertised_up_mbps) VALUES ($1,$2,'Fiber',500,100)`, planID, ispID); err != nil {
		t.Fatal("seed plan:", err)
	}
	service := NewService(pool, bytes.Repeat([]byte{0x6c}, 32))
	for _, tc := range []struct {
		name                   string
		down, up               float64
		wantDown, wantUp       float64
		downDefault, upDefault bool
	}{{"plan defaults", 0, 0, 500, 100, true, true}, {"explicit equal download", 500, 0, 500, 100, false, true}, {"explicit speeds", 650, 80, 650, 80, false, false}} {
		createPlanDefaultsNode(t, ctx, pool, service, planID, tc.name, tc.down, tc.up, tc.wantDown, tc.wantUp, tc.downDefault, tc.upDefault)
	}
}

func createPlanDefaultsNode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, service *Service, planID, name string, down, up, wantDown, wantUp float64, downDefault, upDefault bool) {
	t.Helper()
	input := Input{Name: name, ISPPlanID: &planID, ExpectedDown: down, ExpectedUp: up, Enabled: true, Threads: 4}
	created, replay, err := service.CreateNode(ctx, input, "owner:plan-provenance", "create-"+name)
	if err != nil || replay {
		t.Fatalf("create plan node %q: replay=%v err=%v", name, replay, err)
	}
	var response struct {
		Node struct {
			ID string `json:"id"`
		} `json:"node"`
	}
	if err := json.Unmarshal(created, &response); err != nil || !validUUID(response.Node.ID) {
		t.Fatalf("decode created plan node %q: response=%s err=%v", name, created, err)
	}
	var gotDown, gotUp float64
	var gotDownDefault, gotUpDefault bool
	err = pool.QueryRow(ctx, `SELECT expected_down_mbps,expected_up_mbps,expected_down_isp_default,expected_up_isp_default FROM nodes WHERE id=$1`, response.Node.ID).Scan(&gotDown, &gotUp, &gotDownDefault, &gotUpDefault)
	if err != nil || gotDown != wantDown || gotUp != wantUp || gotDownDefault != downDefault || gotUpDefault != upDefault {
		t.Fatalf("created plan node %q state=%v/%v:%v/%v want %v/%v:%v/%v err=%v", name, gotDown, gotUp, gotDownDefault, gotUpDefault, wantDown, wantUp, downDefault, upDefault, err)
	}
}

func testHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestInstallerTokenRotationAndRevocationIntegration(t *testing.T) {
	pool, ctx := openIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	service := NewService(pool, bytes.Repeat([]byte{0x6c}, 32))
	created, _, err := service.CreateNode(ctx, Input{Name: "installer-node", ExpectedDown: 100, ExpectedUp: 50, Enabled: true, Threads: 4}, "owner:test", "installer-node")
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Node struct {
			ID string `json:"id"`
		} `json:"node"`
	}
	if err := json.Unmarshal(created, &response); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.IssueInstallToken(ctx, "invalid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invalid node: %v", err)
	}
	if _, _, err := service.IssueInstallToken(ctx, "00000000-0000-4000-8000-000000000099"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing node: %v", err)
	}
	first, name, err := service.IssueInstallToken(ctx, response.Node.ID)
	if err != nil || first == "" || name != "installer-node" {
		t.Fatalf("issue token name=%q err=%v", name, err)
	}
	second, _, err := service.IssueInstallToken(ctx, response.Node.ID)
	if err != nil || first == second {
		t.Fatal("rotation failed", err)
	}
	if _, err := service.Enroll(ctx, first, name, "host", "test"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("rotated token accepted: %v", err)
	}
	if err := service.RevokeInstallToken(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := service.RevokeInstallToken(ctx, second); err != nil {
		t.Fatal("repeated revocation", err)
	}
	if err := service.RevokeInstallToken(ctx, ""); err != nil {
		t.Fatal("empty revocation", err)
	}
	if _, err := service.Enroll(ctx, second, name, "host", "test"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("revoked token accepted: %v", err)
	}
	third, _, err := service.IssueInstallToken(ctx, response.Node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Enroll(ctx, third, name, "host", "test"); err != nil {
		t.Fatal("fresh token enrollment", err)
	}
	if err := service.RevokeInstallToken(ctx, third); err != nil {
		t.Fatal("consumed token revocation", err)
	}
	var consumed, revoked bool
	if err := pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL,revoked_at IS NOT NULL FROM node_credentials WHERE token_hash=$1`, hashSecret(third)).Scan(&consumed, &revoked); err != nil || !consumed || revoked {
		t.Fatalf("historical token consumed=%t revoked=%t err=%v", consumed, revoked, err)
	}
}

func TestReissuePendingInstallTokenIntegration(t *testing.T) {
	pool, ctx := openIntegrationPool(t)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	service := NewService(pool, bytes.Repeat([]byte{0x6c}, 32))
	const principal = "owner:test"

	createNode := func(name string, enabled bool) string {
		t.Helper()
		created, replay, err := service.CreateNode(ctx, Input{Name: name, ExpectedDown: 100, ExpectedUp: 50, Enabled: enabled, Threads: 4}, principal, "create-"+name)
		if err != nil || replay {
			t.Fatal("CreateNode failed", name, replay, err)
		}
		var response struct {
			Node struct {
				ID string `json:"id"`
			} `json:"node"`
		}
		if err := json.Unmarshal(created, &response); err != nil || response.Node.ID == "" {
			t.Fatal("CreateNode response decode failed", name, err)
		}
		return response.Node.ID
	}
	enrollmentRows := func(nodeID string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM node_credentials WHERE node_id = $1 AND kind = 'enrollment'`, nodeID).Scan(&n); err != nil {
			t.Fatal("count enrollment rows", err)
		}
		return n
	}
	expectRefused := func(label, nodeID, key string) {
		t.Helper()
		before := enrollmentRows(nodeID)
		token, _, err := service.ReissuePendingInstallToken(ctx, nodeID, principal, key)
		if !errors.Is(err, ErrConflict) {
			t.Fatal(label, "expected ErrConflict, got", err)
		}
		if token != "" {
			t.Fatal(label, "refused reissue returned a non-empty secret")
		}
		if after := enrollmentRows(nodeID); after != before {
			t.Fatal(label, "refused reissue changed enrollment rows", before, after)
		}
	}

	// Paused, never-enrolled node: reissue appends exactly one enrollment row.
	pausedName := "reissue-paused"
	pausedID := createNode(pausedName, false)
	baseline := enrollmentRows(pausedID)

	superseded, name, err := service.ReissuePendingInstallToken(ctx, pausedID, principal, "reissue-key-a")
	if err != nil || superseded == "" || name != pausedName {
		t.Fatal("first reissue failed", name, err)
	}
	if got := enrollmentRows(pausedID); got != baseline+1 {
		t.Fatal("first reissue enrollment rows", baseline, got)
	}

	// Same idempotency key replays the same secret without appending a row.
	replayed, replayName, err := service.ReissuePendingInstallToken(ctx, pausedID, principal, "reissue-key-a")
	if err != nil || replayName != pausedName {
		t.Fatal("idempotent replay failed", replayName, err)
	}
	if replayed != superseded {
		t.Fatal("idempotent replay returned a different token")
	}
	if got := enrollmentRows(pausedID); got != baseline+1 {
		t.Fatal("idempotent replay appended enrollment rows", baseline+1, got)
	}

	// A new idempotency key issues a fresh secret that supersedes the previous one.
	fresh, _, err := service.ReissuePendingInstallToken(ctx, pausedID, principal, "reissue-key-b")
	if err != nil || fresh == "" {
		t.Fatal("fresh reissue failed", err)
	}
	if fresh == superseded {
		t.Fatal("fresh reissue returned the superseded token")
	}
	if got := enrollmentRows(pausedID); got != baseline+2 {
		t.Fatal("fresh reissue enrollment rows", baseline+2, got)
	}

	if _, err := service.Enroll(ctx, superseded, pausedName, "host", "test"); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("superseded token was not rejected", err)
	}
	if _, err := service.Enroll(ctx, fresh, pausedName, "host", "test"); err != nil {
		t.Fatal("fresh token enrollment failed", err)
	}
	if _, err := service.Enroll(ctx, fresh, pausedName, "host", "test"); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("fresh token accepted a second time", err)
	}

	// Now-enrolled node and enabled-but-unregistered node are refused.
	expectRefused("enrolled node", pausedID, "reissue-key-c")
	enabledID := createNode("reissue-enabled", true)
	expectRefused("enabled unregistered node", enabledID, "reissue-key-d")

	// Active SSH installer job blocks reissue; completing the job unblocks it.
	jobNodeName := "reissue-ssh-job"
	jobNodeID := createNode(jobNodeName, false)
	const jobID = "00000000-0000-4000-8000-0000000000a1"
	if _, err := pool.Exec(ctx,
		`INSERT INTO installer_jobs (id, node_id, principal, status, step) VALUES ($1, $2, $3, 'running', 'ssh')`,
		jobID, jobNodeID, principal); err != nil {
		t.Fatal("insert running installer job", err)
	}
	expectRefused("concurrent SSH installer job", jobNodeID, "reissue-key-e")

	if _, err := pool.Exec(ctx,
		`UPDATE installer_jobs SET status = 'succeeded', updated_at = now() WHERE id = $1`, jobID); err != nil {
		t.Fatal("complete installer job", err)
	}
	before := enrollmentRows(jobNodeID)
	afterJob, afterJobName, err := service.ReissuePendingInstallToken(ctx, jobNodeID, principal, "reissue-key-f")
	if err != nil || afterJob == "" || afterJobName != jobNodeName {
		t.Fatal("reissue after installer job completion failed", afterJobName, err)
	}
	if got := enrollmentRows(jobNodeID); got != before+1 {
		t.Fatal("reissue after job enrollment rows", before+1, got)
	}
}
