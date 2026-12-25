//go:build integration

package ipwatch_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/geo"
	"github.com/jooservices/speedtest/internal/center/ipwatch"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/testenv"
)

func newStore(t *testing.T) (*pgxpool.Pool, *agentapi.Postgres) {
	t.Helper()
	pool, store, _ := setup(t)
	return pool, store
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func watcherOf(provider geo.Fallback, logger *slog.Logger) *ipwatch.Watcher {
	return &ipwatch.Watcher{Offline: unavailableGeo{}, Fallbacks: []geo.Fallback{provider}, Logger: logger}
}

func heldLocation() geo.Location {
	return geo.Location{City: "Held", Country: "ZZ", Latitude: 1, Longitude: 2, AccuracyRadius: 25, ASN: 64512, Organisation: "Held Net"}
}

type blockingFallback struct {
	entered     chan struct{}
	release     chan struct{}
	onceEnter   sync.Once
	onceRelease sync.Once
	calls       atomic.Int32
	location    geo.Location
	err         error
	source      string
}

func newBlockingProvider(location geo.Location, err error) *blockingFallback {
	return &blockingFallback{entered: make(chan struct{}), release: make(chan struct{}), location: location, err: err, source: "fixture"}
}

func (b *blockingFallback) Source() string {
	if b.source == "" {
		return "fixture"
	}
	return b.source
}

func (b *blockingFallback) Lookup(ctx context.Context, _ string) (geo.Location, error) {
	if b.calls.Add(1) == 1 {
		b.arm()
		if err := b.wait(ctx); err != nil {
			return geo.Location{}, err
		}
	}
	return b.location, b.err
}

func (b *blockingFallback) arm() { b.onceEnter.Do(func() { close(b.entered) }) }

func (b *blockingFallback) unblock() { b.onceRelease.Do(func() { close(b.release) }) }

func (b *blockingFallback) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.release:
		return nil
	}
}

func waitEntered(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not start")
	}
}

// holdNodeLock takes the node row lock with NOWAIT, so a lock held by ingest fails
// at once and the measured wait is lock acquisition alone, never response time.
func holdNodeLock(ctx context.Context, pool *pgxpool.Pool, node string) (pgx.Tx, time.Duration, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	start := time.Now()
	var id string
	err = tx.QueryRow(ctx, `SELECT id::text FROM nodes WHERE id=$1 FOR NO KEY UPDATE NOWAIT`, node).Scan(&id)
	waited := time.Since(start)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, waited, err
	}
	return tx, waited, nil
}

// waitNodeLockWaiter waits until another backend is blocked on a node row lock.
func waitNodeLockWaiter(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND query LIKE '%FOR NO KEY UPDATE%'`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Log("ipwatch-phase failed=waiter-missing")
	t.Fatal("ingest did not request the node lock after the lookup returned")
}

// assertLookupPrecedesTransaction runs while the provider is blocked. The node lock
// must be free during the lookup; after release, ingest must queue behind the lock
// held here, proving it opened its transaction only after the provider returned.
// Lock wait and total response time are measured and reported separately.
func assertLookupPrecedesTransaction(t *testing.T, pool *pgxpool.Pool, provider *blockingFallback, done <-chan error, started time.Time) {
	t.Helper()
	defer provider.unblock()
	assertNoIngestTransaction(t, pool)
	held, waited, err := holdNodeLock(t.Context(), pool, nodeA)
	if err != nil {
		provider.unblock()
		t.Log("ipwatch-phase failed=node-lock-unavailable")
		t.Fatalf("node lock unavailable during provider lookup: lock wait = %s, err = %v", waited, err)
	}
	defer func() { _ = held.Rollback(context.Background()) }()
	heldAt := time.Now()
	provider.unblock()
	waitNodeLockWaiter(t, pool)
	select {
	case err := <-done:
		t.Fatalf("ingest finished without the node lock: %v", err)
	default:
	}
	if err := held.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	heldFor := time.Since(heldAt)
	if err := waitErr(t, done); err != nil {
		t.Fatal(err)
	}
	response := time.Since(started)
	if response < heldFor {
		t.Fatalf("total response = %s shorter than node lock hold = %s", response, heldFor)
	}
	t.Logf("node lock wait = %s, lock held = %s, total response = %s", waited, heldFor, response)
}

func waitErr(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("ingest did not finish")
	}
	return nil
}

func saveAsync(store *agentapi.Postgres, r agentapi.Result) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := store.SaveResult(context.Background(), nodeA, r)
		done <- err
	}()
	return done
}

func assertCity(t *testing.T, pool *pgxpool.Pool, ip, city string) {
	t.Helper()
	var n int
	err := pool.QueryRow(t.Context(), `SELECT count(*) FROM ip_addresses WHERE ip=$1::inet AND looked_up_at IS NOT NULL AND geo->>'city'=$2`, ip, city).Scan(&n)
	if err != nil || n != 1 {
		t.Fatalf("located %s city %s count %d err %v", ip, city, n, err)
	}
}

func assertUnresolved(t *testing.T, pool *pgxpool.Pool, id, ip string) {
	t.Helper()
	var results, bare int
	err := pool.QueryRow(t.Context(), `SELECT count(*) FROM results WHERE id=$1 AND isp_id IS NULL`, id).Scan(&results)
	if err != nil || results != 1 {
		t.Fatalf("stored result %s count %d err %v", id, results, err)
	}
	err = pool.QueryRow(t.Context(), `SELECT count(*) FROM ip_addresses WHERE ip=$1::inet AND looked_up_at IS NULL`, ip).Scan(&bare)
	if err != nil || bare != 1 {
		t.Fatalf("unresolved address count %d err %v", bare, err)
	}
}

func assertNoIngestTransaction(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	var n int
	err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND state LIKE 'idle in transaction%'`).Scan(&n)
	if err == nil && n != 0 {
		t.Log("ipwatch-phase failed=open-transaction")
	}
	if err != nil || n != 0 {
		t.Fatalf("open transactions = %d, err = %v", n, err)
	}
}

func assertAbsent(t *testing.T, pool *pgxpool.Pool, ip string) {
	t.Helper()
	var results, addresses int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM results WHERE ip=$1::inet`, ip).Scan(&results); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM ip_addresses WHERE ip=$1::inet`, ip).Scan(&addresses); err != nil {
		t.Fatal(err)
	}
	if results != 0 || addresses != 0 {
		t.Fatalf("abandoned rows results=%d addresses=%d", results, addresses)
	}
}

// TestAC1NeverSeenAddressLockIsNotHeldDuringLookupIntegration measures the node
// row lock while a provider for a never-seen address is still blocked.
func TestAC1NeverSeenAddressLockIsNotHeldDuringLookupIntegration(t *testing.T) {
	pool, store := newStore(t)
	provider := newBlockingProvider(heldLocation(), nil)
	store.Hook = watcherOf(provider, discardLogger())
	defer provider.unblock()
	sample := result(501, 1, "203.0.113.50")
	started := time.Now()
	done := saveAsync(store, sample)
	waitEntered(t, provider.entered)
	assertLookupPrecedesTransaction(t, pool, provider, done, started)
	if provider.calls.Load() != 1 {
		t.Fatalf("provider calls = %d", provider.calls.Load())
	}
	assertCity(t, pool, "203.0.113.50", "Held")
	if scalar(t, pool, `SELECT count(*) FROM results WHERE id=$1`, sample.ID) != 1 {
		t.Fatal("result was not stored once")
	}
}

// TestAC2FailedLookupStoresResultAndLeavesNoTransactionIntegration stores a result
// when every provider fails, keeps the address unresolved, and holds no transaction
// across the lookup or after it returns.
func TestAC2FailedLookupStoresResultAndLeavesNoTransactionIntegration(t *testing.T) {
	pool, store := newStore(t)
	var logs bytes.Buffer
	provider := newBlockingProvider(geo.Location{}, errors.New("provider down"))
	store.Hook = watcherOf(provider, slog.New(slog.NewTextHandler(&logs, nil)))
	defer provider.unblock()
	ip := "203.0.113.88"
	first := result(880, 1, ip)
	started := time.Now()
	done := saveAsync(store, first)
	waitEntered(t, provider.entered)
	assertLookupPrecedesTransaction(t, pool, provider, done, started)
	assertUnresolved(t, pool, first.ID, ip)
	if !strings.Contains(logs.String(), "public IP location unavailable") {
		t.Fatalf("missing diagnostic: %s", logs.String())
	}
	second := result(881, 2, ip)
	save(t, store, nodeA, second)
	if provider.calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want a later attempt", provider.calls.Load())
	}
	assertUnresolved(t, pool, second.ID, ip)
	assertNoIngestTransaction(t, pool)
}

// TestAC2ProviderDeadlineStoresResultUnresolvedIntegration blocks the provider past
// the watcher lookup deadline. Ingest must succeed, store the result once, leave the
// address unresolved with a diagnostic, and hold no transaction during or after.
func TestAC2ProviderDeadlineStoresResultUnresolvedIntegration(t *testing.T) {
	pool, store := newStore(t)
	var logs bytes.Buffer
	provider := newBlockingProvider(heldLocation(), nil)
	defer provider.unblock()
	watcher := watcherOf(provider, slog.New(slog.NewTextHandler(&logs, nil)))
	watcher.Providers = geo.ProviderConfig{Timeout: 100 * time.Millisecond}
	store.Hook = watcher
	ip := "203.0.113.89"
	sample := result(890, 1, ip)
	done := saveAsync(store, sample)
	waitEntered(t, provider.entered)
	assertNoIngestTransaction(t, pool)
	if err := waitErr(t, done); err != nil {
		t.Fatalf("provider deadline must not fail ingest: %v", err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("provider calls = %d", provider.calls.Load())
	}
	if scalar(t, pool, `SELECT count(*) FROM results WHERE id=$1`, sample.ID) != 1 {
		t.Fatal("result was not stored once")
	}
	assertUnresolved(t, pool, sample.ID, ip)
	if !strings.Contains(logs.String(), "public IP location unavailable") {
		t.Fatalf("missing diagnostic: %s", logs.String())
	}
	assertNoIngestTransaction(t, pool)
}

// TestConcurrentStrongerMergeDecidesLinkedISPIntegration lets another writer store a
// higher ranked geolite2 identity while the fallback for the same never-seen address
// is blocked. The weaker fixture answer must not override it: cached geo, address ISP
// and result ISP all carry the merged ASN 64513.
func TestConcurrentStrongerMergeDecidesLinkedISPIntegration(t *testing.T) {
	pool, store := newStore(t)
	weaker := heldLocation()
	weaker.Organisation = "Fixture Net"
	provider := newBlockingProvider(weaker, nil)
	defer provider.unblock()
	store.Hook = watcherOf(provider, discardLogger())
	ip := "203.0.113.91"
	sample := result(910, 1, ip)
	done := saveAsync(store, sample)
	waitEntered(t, provider.entered)
	assertAbsent(t, pool, ip)
	stronger := geo.Location{City: "Strong", Country: "ZZ", Latitude: 3, Longitude: 4, AccuracyRadius: 10, ASN: 64513, Organisation: "Strong Net"}
	if _, _, err := geo.NewPostgresCache(pool).Merge(t.Context(), ip, stronger, "geolite2"); err != nil {
		t.Fatalf("concurrent merge: %v", err)
	}
	provider.unblock()
	if err := waitErr(t, done); err != nil {
		t.Fatal(err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("provider calls = %d", provider.calls.Load())
	}
	if scalar(t, pool, `SELECT count(*) FROM results WHERE id=$1`, sample.ID) != 1 {
		t.Fatal("result was not stored exactly once")
	}
	cached, _, found, err := geo.NewPostgresCache(pool).Get(t.Context(), ip)
	if err != nil || !found || cached.ASN != 64513 {
		t.Fatalf("cached ASN = %d found = %v err = %v, want 64513", cached.ASN, found, err)
	}
	linked := scalar(t, pool, `SELECT count(*) FROM results r
		JOIN ip_addresses a ON a.ip=r.ip AND a.isp_id=r.isp_id
		JOIN isps i ON i.id=a.isp_id
		WHERE r.id=$1 AND i.asn=64513`, sample.ID)
	if linked != 1 {
		t.Fatalf("address and result ISP not consistently ASN 64513: matches = %d", linked)
	}
	assertNoIngestTransaction(t, pool)
}

// awaitOnce reads the ingest outcome at most once, bounded, so deferred cleanup
// can always drain a save even after the test body consumed it.
func awaitOnce(done <-chan error) func() error {
	var once sync.Once
	var err error
	return func() error {
		once.Do(func() {
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				err = context.DeadlineExceeded
			}
		})
		return err
	}
}

// TestPendingCommitSharesLookupIntegration covers the gap between lookup completion
// and commit: nodeA's answer is ready but its ingest waits on a held node lock while
// nodeB stores a distinct result for the same address. One provider call in total.
func TestPendingCommitSharesLookupIntegration(t *testing.T) {
	pool, store := newStore(t)
	provider := newBlockingProvider(heldLocation(), nil)
	store.Hook = watcherOf(provider, discardLogger())
	ip := "203.0.113.93"
	finish := awaitOnce(saveAsync(store, result(930, 1, ip)))
	defer func() {
		if ferr := finish(); ferr != nil {
			t.Errorf("finish ingest: %v", ferr)
		}
	}()
	defer provider.unblock()
	waitEntered(t, provider.entered)
	held, _, err := holdNodeLock(t.Context(), pool, nodeA)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback(context.Background()) }()
	provider.unblock()
	waitNodeLockWaiter(t, pool)
	save(t, store, nodeB, result(931, 2, ip))
	if err = held.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = finish(); err != nil {
		t.Fatal(err)
	}
	if n := provider.calls.Load(); n != 1 {
		t.Fatalf("provider calls = %d", n)
	}
	assertCity(t, pool, ip, "Held")
}

// TestReplayOfUnresolvedResultSpendsNoLookupIntegration replays a result stored while
// quota was exhausted after the provider recovers: the duplicate costs no provider
// call, and the next distinct result for the address is still looked up and enriched.
func TestReplayOfUnresolvedResultSpendsNoLookupIntegration(t *testing.T) {
	pool, store := newStore(t)
	store.Hook = watcherOf(exhaustedProvider{}, discardLogger())
	ip := "203.0.113.92"
	stored := result(920, 1, ip)
	save(t, store, nodeA, stored)
	assertUnresolved(t, pool, stored.ID, ip)
	provider := newBlockingProvider(heldLocation(), nil)
	provider.unblock()
	store.Hook = watcherOf(provider, discardLogger())
	duplicate, err := store.SaveResult(t.Context(), nodeA, stored)
	if err != nil || !duplicate || provider.calls.Load() != 0 {
		t.Fatal(duplicate, err, provider.calls.Load())
	}
	next := result(921, 2, ip)
	save(t, store, nodeA, next)
	if n := provider.calls.Load(); n != 1 {
		t.Fatalf("provider calls = %d", n)
	}
	assertCity(t, pool, ip, "Held")
	if scalar(t, pool, `SELECT count(*) FROM results WHERE id=$1 AND isp_id IS NOT NULL`, next.ID) != 1 {
		t.Fatal(next.ID)
	}
}

func TestAbandonedLookupWritesNothing(t *testing.T) {
	pool, store := newStore(t)
	provider := newBlockingProvider(heldLocation(), nil)
	store.Hook = watcherOf(provider, discardLogger())
	defer provider.unblock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := store.SaveResult(ctx, nodeA, result(77, 1, "203.0.113.77"))
		done <- err
	}()
	waitEntered(t, provider.entered)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned ingest error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("abandoned ingest waited for the provider")
	}
	assertAbsent(t, pool, "203.0.113.77")
}

type countingFallback struct{ calls atomic.Int32 }

func (c *countingFallback) Source() string { return "counted" }

func (c *countingFallback) Lookup(context.Context, string) (geo.Location, error) {
	c.calls.Add(1)
	return geo.Location{}, errors.New("provider down")
}

type statementTrace struct {
	mu  sync.Mutex
	sql []string
}

func (s *statementTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sql = append(s.sql, data.SQL)
	return ctx
}

func (s *statementTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (s *statementTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}
func (s *statementTrace) TraceBatchQuery(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchQueryData) {
	s.TraceQueryStart(ctx, conn, pgx.TraceQueryStartData{SQL: data.SQL, Args: data.Args})
}
func (s *statementTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (s *statementTrace) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]string(nil), s.sql...)
	s.sql = nil
	return out
}

func openTracedPool(t *testing.T, trace *statementTrace) *pgxpool.Pool {
	t.Helper()
	env, err := godotenv.Read("../../../.env")
	if err != nil {
		t.Fatal(err)
	}
	testenv.Apply(t, env)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal(err)
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.Database.DSN())
	if err != nil {
		t.Fatal(err)
	}
	poolCfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(t.Context(), poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func ingestSQL(sqls []string) []string {
	kept := make([]string, 0, len(sqls))
	for _, sql := range sqls {
		line := strings.Join(strings.Fields(sql), " ")
		switch line {
		case "begin", "commit", "rollback":
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

func countContains(sqls []string, needle string) int {
	n := 0
	for _, sql := range sqls {
		if strings.Contains(sql, needle) {
			n++
		}
	}
	return n
}

func assertWarmSQL(t *testing.T, sqls []string) {
	t.Helper()
	cacheReads := countContains(sqls, "FROM ip_addresses WHERE ip=$1::inet")
	locks := countContains(sqls, "FOR NO KEY UPDATE")
	if len(sqls) != 8 || cacheReads != 1 || locks != 1 {
		t.Fatalf("statements=%d cacheReads=%d locks=%d %#v", len(sqls), cacheReads, locks, sqls)
	}
}

func seedWarmAddress(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO isps(id,asn,organisation,name) VALUES ('00000000-0000-4000-8000-0000000000aa',64512,'Fixture Network','Fixture Network')`)
	if err != nil {
		t.Fatal(err)
	}
	geoJSON := `{"city":"Fixture city","country":"ZZ","latitude":1,"longitude":1,"accuracy_radius":25,"asn":64512,"organisation":"Fixture Network"}`
	_, err = pool.Exec(t.Context(), `INSERT INTO ip_addresses(ip,geo,source,looked_up_at,isp_id) VALUES ('203.0.113.50',$1::jsonb,'geolite2',now(),'00000000-0000-4000-8000-0000000000aa')`, geoJSON)
	if err != nil {
		t.Fatal(err)
	}
}

// TestAC3WarmAddressSkipsProviderAndExtraQueryIntegration keeps the common path
// on the cache: no provider call and the measured eight statements, with one
// cache read and one node lock.
func TestAC3WarmAddressSkipsProviderAndExtraQueryIntegration(t *testing.T) {
	_, store, _ := setup(t)
	trace := &statementTrace{}
	pool := openTracedPool(t, trace)
	store.Pool = pool
	seedWarmAddress(t, pool)
	offline := &locator{}
	provider := &countingFallback{}
	store.Hook = &ipwatch.Watcher{Offline: offline, Fallbacks: []geo.Fallback{provider}, Logger: discardLogger()}
	trace.take()
	save(t, store, nodeA, result(7, 7, "203.0.113.50"))
	if offline.calls.Load() != 0 || provider.calls.Load() != 0 {
		t.Fatalf("provider calls offline=%d fallback=%d", offline.calls.Load(), provider.calls.Load())
	}
	assertWarmSQL(t, ingestSQL(trace.take()))
}

// TestSameAddressPredecessorSkipsHistoryDeleteIntegration is the statement-count control: a warm result whose
// predecessor has the same address issues no node_ip_history statement. The old code issued a no-op DELETE.
func TestSameAddressPredecessorSkipsHistoryDeleteIntegration(t *testing.T) {
	_, store, _ := setup(t)
	trace := &statementTrace{}
	pool := openTracedPool(t, trace)
	store.Pool = pool
	seedWarmAddress(t, pool)
	store.Hook = &ipwatch.Watcher{Offline: &locator{}, Fallbacks: []geo.Fallback{&countingFallback{}}, Logger: discardLogger()}
	save(t, store, nodeA, result(7, 7, "203.0.113.50"))
	trace.take()
	save(t, store, nodeA, result(8, 8, "203.0.113.50"))
	sqls := ingestSQL(trace.take())
	if n := countContains(sqls, "DELETE FROM node_ip_history"); n != 0 || len(sqls) != 7 {
		t.Fatalf("history deletes=%d, total statements=%d, want 0 and 7: %#v", n, len(sqls), sqls)
	}
}

// TestSameAddressPredecessorStillDeletesExistingHistoryIntegration is the semantic control: an existing history
// record for the new result is still deleted when the predecessor has the same address.
func TestSameAddressPredecessorStillDeletesExistingHistoryIntegration(t *testing.T) {
	_, store, _ := setup(t)
	trace := &statementTrace{}
	pool := openTracedPool(t, trace)
	store.Pool = pool
	seedWarmAddress(t, pool)
	store.Hook = &ipwatch.Watcher{Offline: &locator{}, Fallbacks: []geo.Fallback{&countingFallback{}}, Logger: discardLogger()}
	save(t, store, nodeA, result(7, 7, "203.0.113.50"))
	sample := result(8, 8, "203.0.113.50")
	if _, err := pool.Exec(t.Context(), `INSERT INTO node_ip_history(id,node_id,ts,to_ip) VALUES ($1,$2,now(),'203.0.113.50')`, sample.ID, nodeA); err != nil {
		t.Fatal(err)
	}
	trace.take()
	save(t, store, nodeA, sample)
	sqls := ingestSQL(trace.take())
	if n := countContains(sqls, "DELETE FROM node_ip_history"); n != 1 {
		t.Fatalf("history deletes = %d, want 1: %#v", n, sqls)
	}
	if scalar(t, pool, `SELECT count(*) FROM node_ip_history WHERE id=$1`, sample.ID) != 0 {
		t.Fatal("history record for same-address result was kept")
	}
}
