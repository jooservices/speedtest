//go:build integration

package alerts

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/testenv"
)

func TestAC3AC4UnknownEventEmissionUsesLiveSettingsIntegration(t *testing.T) {
	pool, ctx := eventSettingsIntegrationDB(t)
	const nodeID = "20000000-0000-4000-8000-000000000204"
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps,created_at)
		VALUES ($1,'unknown-event',100,50,now())`, nodeID); err != nil {
		t.Fatal("create unknown-event fixture node")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin unknown-event fixture transaction")
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	store := &Store{DB: pool, Random: rand.Reader}
	eventID, err := store.insertCatalogEvent(ctx, tx, "unregistered.test_event", nodeID, "info", "Unknown event", "Fixture", "", []string{"email"}, map[string]string{}, time.Now().UTC())
	if err != nil {
		t.Fatal("emit unknown catalog event")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("commit unknown-event fixture transaction")
	}
	var eventKey string
	if err := pool.QueryRow(ctx, `SELECT event_key FROM alert_events WHERE id=$1`, eventID).Scan(&eventKey); err != nil || eventKey != "unregistered.test_event" {
		t.Fatalf("unknown event key = %q, %v", eventKey, err)
	}
	var queued bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM alert_notification_outbox WHERE event_id=$1 AND channels @> ARRAY['email']::text[]
	)`, eventID).Scan(&queued); err != nil || !queued {
		t.Fatalf("unknown event email delivery queued = %t, %v; want true", queued, err)
	}
}

func eventSettingsIntegrationDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	path, err := filepath.Abs("../../../.env")
	if err != nil {
		t.Fatal("worktree environment path is invalid")
	}
	values, err := godotenv.Read(path)
	if err != nil {
		t.Fatal("worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil || db.CheckDestructiveAllowed(cfg.AppEnv) != nil {
		t.Fatal("integration tests require a configured worktree test database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal("cannot connect to the configured worktree database")
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}
