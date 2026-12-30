//go:build integration

package dashboard

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/center/stats"
	"github.com/jooservices/speedtest/internal/shared/config"
)

type concurrentDashboardDB struct {
	*pgxpool.Pool
	insert func() error
	done   bool
}

func (db *concurrentDashboardDB) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	rows, err := db.Pool.Query(ctx, query, args...)
	if err != nil || db.done {
		return rows, err
	}
	db.done = true
	if err := db.insert(); err != nil {
		rows.Close()
		return nil, err
	}
	return rows, nil
}

type dashboardNodeSource struct{ id string }

func (n dashboardNodeSource) ListNodeViews(context.Context, int, int) ([]NodeView, int, error) {
	return []NodeView{{ID: n.id, Node: map[string]any{"id": n.id, "name": "Concurrent dashboard"}}}, 1, nil
}

type summaryOnlyStats struct{ store *stats.Store }

func (s summaryOnlyStats) SummaryOverview(ctx context.Context, q stats.Query) (stats.Overview, error) {
	return s.store.SummaryOverview(ctx, q)
}
func (summaryOnlyStats) Series(context.Context, stats.Query, bool, int) ([]stats.Series, error) {
	return []stats.Series{}, nil
}

func openDashboardIntegrationDB(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	values, err := godotenv.Read(filepath.Join("..", "..", "..", ".env"))
	if err != nil {
		t.Fatal("a configured worktree .env is required")
	}
	for key, value := range values {
		t.Setenv(key, value)
	}
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid worktree test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal("cannot connect to configured worktree database")
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}

func TestSnapshotKeepsDashboardCountsConsistentDuringRateLimitIngestion(t *testing.T) {
	pool, ctx := openDashboardIntegrationDB(t)
	const node = "00000000-0000-4000-8000-000000000080"
	now := time.Now().UTC().Truncate(time.Second)
	from := now.Add(-2 * time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'Concurrent dashboard',100,50)`, node); err != nil {
		t.Fatal("could not create dashboard node")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES ('203.0.113.80')`); err != nil {
		t.Fatal("could not create dashboard IP")
	}
	for i, at := range []time.Time{from.Add(time.Hour), from.Add(90 * time.Minute)} {
		insertDashboardSuccess(t, pool, ctx, node, i+1, at)
	}
	interleaved := &concurrentDashboardDB{Pool: pool, insert: func() error {
		_, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,threads,error,engine,failure_class)
			VALUES ('00000000-0000-4000-8000-000000000083',$1,$2,'failed',4,'Too many requests','ookla','rate_limited')`, node, now.Add(-15*time.Minute))
		return err
	}}
	statsStore := &stats.Store{DB: interleaved}
	store := Store{Nodes: dashboardNodeSource{id: node}, Stats: summaryOnlyStats{statsStore}, Results: &fakeResults{}, Alerts: &fakeAlerts{}, Now: func() time.Time { return now }}
	query := stats.Query{From: from, To: now, PreviousFrom: from.Add(-2 * time.Hour), PreviousTo: from}
	snapshot, err := store.Snapshot(ctx, query)
	if err != nil {
		t.Fatal("dashboard snapshot failed", err)
	}
	if len(snapshot.Nodes) != 1 || snapshot.Current.Count != 2 || snapshot.Current.RateLimited != 0 || snapshot.Current.Success == nil || *snapshot.Current.Success != 100 || snapshot.Nodes[0].Summary.Count != 2 || snapshot.Nodes[0].Summary.SuccessRate == nil || *snapshot.Nodes[0].Summary.SuccessRate != 100 {
		t.Fatalf("dashboard mixed snapshots = fleet %+v node %+v", snapshot.Current, snapshot.Nodes[0].Summary)
	}
	var inserted int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM results WHERE failure_class='rate_limited'`).Scan(&inserted); err != nil || inserted != 1 {
		t.Fatalf("concurrent rate-limit fixture count = %d, error %v", inserted, err)
	}
}

func TestSnapshotKeepsFleetPingAndIPWithCountDuringIngestion(t *testing.T) {
	pool, ctx := openDashboardIntegrationDB(t)
	const node = "00000000-0000-4000-8000-000000000094"
	to := time.Now().UTC().Truncate(time.Second)
	from := to.Add(-2 * time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'Coherent fleet',100,50)`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES ('203.0.113.80'),('203.0.113.81')`); err != nil {
		t.Fatal(err)
	}
	insertDashboardSuccess(t, pool, ctx, node, 1, from.Add(time.Hour))
	interleaved := &concurrentDashboardDB{Pool: pool, insert: func() error {
		_, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,threads,engine,ip,server)
			VALUES ('00000000-0000-4000-8000-000000000082',$1,$2,'ok',100,50,30,4,'ookla','203.0.113.81','{"name":"Fixture"}')`, node, from.Add(90*time.Minute))
		if err != nil {
			return err
		}
		_, err = pool.Exec(ctx, `INSERT INTO node_ip_history(id,node_id,ts,from_ip,to_ip)
			VALUES ('00000000-0000-4000-8000-000000000095',$1,$2,'203.0.113.80','203.0.113.81')`, node, from.Add(90*time.Minute))
		return err
	}}
	store := &Store{Nodes: dashboardNodeSource{id: node}, Stats: summaryOnlyStats{&stats.Store{DB: interleaved}}, Results: &fakeResults{}, Alerts: &fakeAlerts{}}
	query := stats.Query{From: from, To: to, PreviousFrom: from.Add(-2 * time.Hour), PreviousTo: from}
	snapshot, err := store.Snapshot(ctx, query)
	if err != nil || snapshot.Current.Count != 1 || snapshot.Current.Ping == nil || *snapshot.Current.Ping != 10 || snapshot.Current.IPs != 0 {
		t.Fatalf("mixed fleet statement snapshot: %+v err=%v", snapshot.Current, err)
	}
	if len(snapshot.Nodes) != 1 || snapshot.Nodes[0].Summary.Count != 1 || snapshot.Nodes[0].Summary.Ping.Mean == nil || *snapshot.Nodes[0].Summary.Ping.Mean != 10 {
		t.Fatalf("node metrics disagree with the fleet statement snapshot: %+v", snapshot.Nodes)
	}
	fresh, err := (&stats.Store{DB: pool}).SummaryOverview(ctx, query)
	if err != nil || len(fresh.Items) != 1 || fresh.Items[0].Current.Count != 2 || fresh.Current.Ping == nil || *fresh.Current.Ping != 20 || fresh.Current.IPChanges != 1 {
		t.Fatalf("fresh overview did not see committed insertion: %+v err=%v", fresh, err)
	}
}

func TestSnapshotDoesNotReuseSummaryOnlyCache(t *testing.T) {
	pool, ctx := openDashboardIntegrationDB(t)
	const node = "00000000-0000-4000-8000-000000000090"
	firstTo := time.Now().UTC().Truncate(5 * time.Second).Add(time.Second)
	from := firstTo.Add(-2 * time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'Window consistency',100,50)`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES ('203.0.113.80'),('203.0.113.81')`); err != nil {
		t.Fatal(err)
	}
	insertDashboardSuccess(t, pool, ctx, node, 1, from.Add(time.Hour))
	clock := firstTo
	statsStore := &stats.Store{DB: pool, SummaryTTL: 5 * time.Second, Now: func() time.Time { return clock }}
	first := stats.Query{From: from, To: firstTo, PreviousFrom: from.Add(-2 * time.Hour), PreviousTo: from, Relative: true}
	primed, err := statsStore.Summary(ctx, first)
	if err != nil || len(primed) != 1 || primed[0].Current.Count != 1 {
		t.Fatalf("primed summary = %+v, err = %v", primed, err)
	}
	// This result is inside the same canonical window. The summary-only cache
	// retains its earlier value, while the dashboard must read its own coherent
	// count, ping and IP aggregate from one fresh statement.
	insertDashboardSuccess(t, pool, ctx, node, 2, from.Add(90*time.Minute))
	if _, err := pool.Exec(ctx, `UPDATE results SET ping_ms=30 WHERE id='00000000-0000-4000-8000-000000000082'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_ip_history(id,node_id,ts,from_ip,to_ip)
		VALUES ('00000000-0000-4000-8000-000000000091',$1,$2,'203.0.113.80','203.0.113.81')`, node, from.Add(90*time.Minute)); err != nil {
		t.Fatal(err)
	}
	uncached, err := (&stats.Store{DB: pool}).SummaryOverview(ctx, first)
	if err != nil || uncached.Items[0].Current.Count != 2 || uncached.Current.Ping == nil || *uncached.Current.Ping != 20 || uncached.Current.IPChanges != 1 {
		t.Fatalf("fresh read did not see late ingestion: %+v err=%v", uncached, err)
	}
	stillPrimed, err := statsStore.Summary(ctx, first)
	if err != nil || stillPrimed[0].Current.Count != 1 {
		t.Fatalf("summary-only cache did not retain its value: %+v err=%v", stillPrimed, err)
	}
	second := first
	second.To = firstTo.Add(2 * time.Second)
	second.From = second.To.Add(-2 * time.Hour)
	second.PreviousTo = second.From
	second.PreviousFrom = second.PreviousTo.Add(-2 * time.Hour)
	store := &Store{Nodes: dashboardNodeSource{id: node}, Stats: summaryOnlyStats{statsStore}, Results: &fakeResults{}, Alerts: &fakeAlerts{}, Now: func() time.Time { return second.To }}
	cache := &Cached{Source: store, TTL: 5 * time.Second, Now: func() time.Time { return clock }}
	snapshot, err := cache.Snapshot(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Current.Count != 2 || snapshot.Current.Ping == nil || *snapshot.Current.Ping != 20 || snapshot.Current.IPs != 1 {
		t.Fatalf("dashboard reused summary-only data or mixed fleet metrics: %+v", snapshot.Current)
	}
	clock = firstTo.Add(6 * time.Second)
	refreshed := second
	refreshed.To = clock
	refreshed.From = refreshed.To.Add(-2 * time.Hour)
	refreshed.PreviousTo = refreshed.From
	refreshed.PreviousFrom = refreshed.PreviousTo.Add(-2 * time.Hour)
	snapshot, err = cache.Snapshot(ctx, refreshed)
	if err != nil || snapshot.Current.Count != 2 || snapshot.Current.Ping == nil || *snapshot.Current.Ping != 20 || snapshot.Current.IPs != 1 {
		t.Fatalf("dashboard did not refresh after TTL: %+v err=%v", snapshot.Current, err)
	}
}

func TestCachedDashboardSeparatesExplicitWindowsWithinOneTTLStep(t *testing.T) {
	pool, ctx := openDashboardIntegrationDB(t)
	const node = "00000000-0000-4000-8000-000000000092"
	to := time.Now().UTC().Truncate(5 * time.Second).Add(time.Second)
	from := to.Add(-2 * time.Hour)
	if _, err := pool.Exec(ctx, `INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'Explicit windows',100,50)`, node); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses(ip) VALUES ('203.0.113.80')`); err != nil {
		t.Fatal(err)
	}
	insertDashboardSuccess(t, pool, ctx, node, 1, from.Add(time.Hour))
	insertDashboardSuccess(t, pool, ctx, node, 2, to.Add(500*time.Millisecond))
	store := &Store{Nodes: dashboardNodeSource{id: node}, Stats: summaryOnlyStats{&stats.Store{DB: pool, SummaryTTL: 5 * time.Second}}, Results: &fakeResults{}, Alerts: &fakeAlerts{}}
	cache := &Cached{Source: store, TTL: 5 * time.Second, Now: func() time.Time { return to }}
	first := stats.Query{From: from, To: to, PreviousFrom: from.Add(-2 * time.Hour), PreviousTo: from}
	second := first
	second.To = to.Add(time.Second)
	oldWindow, err := cache.Snapshot(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	newWindow, err := cache.Snapshot(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if oldWindow.Current.Count != 1 || newWindow.Current.Count != 2 {
		t.Fatalf("explicit dashboard windows reused one cache entry: first=%d second=%d", oldWindow.Current.Count, newWindow.Current.Count)
	}
}

func insertDashboardSuccess(t *testing.T, pool *pgxpool.Pool, ctx context.Context, node string, index int, at time.Time) {
	t.Helper()
	id := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x80+index)
	if _, err := pool.Exec(ctx, `INSERT INTO results(id,node_id,ts,status,down_mbps,up_mbps,ping_ms,threads,engine,ip,server)
		VALUES ($1,$2,$3,'ok',100,50,10,4,'ookla','203.0.113.80','{"name":"Fixture"}')`, id, node, at); err != nil {
		t.Fatal("could not create dashboard result")
	}
}
