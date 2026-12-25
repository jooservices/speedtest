// Package ipwatch maintains measurement-ordered public-IP history atomically
// with result ingestion. It implements agentapi.ResultHook.
package ipwatch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/geo"
	"github.com/jooservices/speedtest/internal/center/geo/budget"
	"github.com/jooservices/speedtest/internal/center/isp"
)

// Watcher uses transaction-local geo caching and shared provider rate limits.
// Callers must serialize ingestion by locking the node before result insertion.
type Watcher struct {
	Offline geo.Geo
	// Reader is the offline reader behind Offline; the center runs its database updaters on it.
	Reader    *geo.Reader
	Fallbacks []geo.Fallback
	Budget    *budget.Broker
	Providers geo.ProviderConfig
	// Consensus asks every fallback provider and keeps the majority answer (SPEEDTEST_GEO_CONSENSUS).
	Consensus bool
	Logger    *slog.Logger

	lookupMu sync.Mutex
	inflight map[string]*lookupSlot
}

// Open configures offline and fallback geolocation from the documented env keys.
func Open(logger *slog.Logger, databases ...budget.DB) (*Watcher, func() error, error) {
	return open(logger, nil, databases...)
}

// OpenObserved configures providers with a bounded metrics observer before constructing them.
func OpenObserved(logger *slog.Logger, database budget.DB, observe func(string, string)) (*Watcher, func() error, error) {
	return open(logger, observe, database)
}

func open(logger *slog.Logger, observe func(string, string), databases ...budget.DB) (*Watcher, func() error, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cfg, err := geo.ProviderConfigFromEnv()
	if err != nil {
		return nil, nil, err
	}
	cfg.Observe = observe
	var broker *budget.Broker
	if len(databases) > 0 {
		broker, err = geo.NewBudgetBroker(cfg, budget.NewPostgresStore(databases[0]))
		if err != nil {
			return nil, nil, err
		}
		cfg.Budget = broker
	}
	providers, err := geo.NewFallbackProviders(cfg)
	if err != nil {
		return nil, nil, err
	}
	if cfg.IPAPIEnabled {
		logger.Warn("ip-api free endpoint sends IP addresses over plaintext HTTP and is for non-commercial use only")
	}
	reader, err := geo.Open(geo.ConfigFromEnv(), logger)
	if err != nil {
		return nil, nil, err
	}
	return &Watcher{Offline: reader, Reader: reader, Fallbacks: providers, Budget: broker, Providers: cfg,
		Consensus: cfg.Consensus, Logger: logger}, reader.Close, nil
}

// boundCache retains the inet key already locked by ingestion. Resolver may
// present an IPv4-mapped IPv6 address to providers as IPv4; cache persistence
// must still target the original result address, not a second unlocked row.
type boundCache struct {
	geo.Cache
	ip string
}

func (c boundCache) Get(ctx context.Context, _ string) (geo.Location, string, bool, error) {
	return c.Cache.Get(ctx, c.ip)
}
func (c boundCache) Put(ctx context.Context, _ string, l geo.Location, source string) error {
	return c.Cache.Put(ctx, c.ip, l, source)
}

func (c boundCache) Merge(ctx context.Context, _ string, location geo.Location, source string) (geo.Location, string, error) {
	if merger, ok := c.Cache.(interface {
		Merge(context.Context, string, geo.Location, string) (geo.Location, string, error)
	}); ok {
		return merger.Merge(ctx, c.ip, location, source)
	}
	if err := c.Cache.Put(ctx, c.ip, location, source); err != nil {
		return geo.Location{}, "", err
	}
	return location, source, nil
}

type position struct{ id, ip string }

// placement is the stored sample and its adjacent IP-bearing samples in (ts,id) order.
type placement struct {
	ts            time.Time
	ip            string
	before, after *position
	hasHistory    bool
}

// placementQuery reads the stored row (PostgreSQL microsecond ts, canonical host(ip)) and both neighbours in one
// statement. $1 is the result and $2 the node in every probe. Each LATERAL probe is a strict (ts,id) row comparison,
// so equal timestamps are ordered by UUID, and it can use the partial (node_id,ts,id) timeline index; the planner
// still chooses the actual plan.
const placementQuery = `SELECT r.ts,host(r.ip),b.id::text,host(b.ip),a.id::text,host(a.ip),EXISTS(SELECT 1 FROM node_ip_history h WHERE h.id=r.id) FROM results r
 LEFT JOIN LATERAL (SELECT x.id,x.ip FROM results x WHERE x.node_id=$2 AND x.ip IS NOT NULL AND (x.ts,x.id)<(r.ts,r.id)
	ORDER BY x.ts DESC,x.id DESC LIMIT 1) b ON true
 LEFT JOIN LATERAL (SELECT x.id,x.ip FROM results x WHERE x.node_id=$2 AND x.ip IS NOT NULL AND (x.ts,x.id)>(r.ts,r.id)
	ORDER BY x.ts ASC,x.id ASC LIMIT 1) a ON true
 WHERE r.id=$1 AND r.node_id=$2 AND r.ip IS NOT NULL`

// locate replaces three reads (stored row, older and newer neighbour) with one. It returns pgx.ErrNoRows when the
// stored row has no address. The caller's node lock serializes ingestion, so one snapshot sees the same rows.
func locate(ctx context.Context, tx pgx.Tx, node, id string) (placement, error) {
	var p placement
	var beforeID, beforeIP, afterID, afterIP *string
	if err := tx.QueryRow(ctx, placementQuery, id, node).Scan(&p.ts, &p.ip, &beforeID, &beforeIP, &afterID, &afterIP, &p.hasHistory); err != nil {
		return placement{}, err
	}
	p.before, p.after = optionalPosition(beforeID, beforeIP), optionalPosition(afterID, afterIP)
	return p, nil
}

func optionalPosition(id, ip *string) *position {
	if id == nil || ip == nil {
		return nil
	}
	return &position{id: *id, ip: *ip}
}

func setBoundary(ctx context.Context, tx pgx.Tx, node, id, ip string, previous *position) error {
	if previous != nil && previous.ip == ip {
		_, err := tx.Exec(ctx, `DELETE FROM node_ip_history WHERE id=$1`, id)
		return err
	}
	var from *string
	if previous != nil {
		from = &previous.ip
	}
	_, err := tx.Exec(ctx, `INSERT INTO node_ip_history(id,node_id,ts,from_ip,to_ip,from_isp_id,to_isp_id)
 SELECT r.id,r.node_id,r.ts,$2::inet,r.ip,
	(SELECT isp_id FROM ip_addresses WHERE ip IS NOT DISTINCT FROM $2::inet),
	(SELECT isp_id FROM ip_addresses WHERE ip=r.ip)
 FROM results r WHERE r.id=$1 AND r.node_id=$3
	 ON CONFLICT(id) DO UPDATE SET from_ip=EXCLUDED.from_ip,from_isp_id=EXCLUDED.from_isp_id,to_isp_id=EXCLUDED.to_isp_id`, id, from, node)
	return err
}

// AfterResultStored repairs at most two boundaries. The result is already stored
// and replays never reach this method. Every write uses the caller's transaction.
func (w *Watcher) AfterResultStored(ctx context.Context, tx pgx.Tx, node string, r agentapi.Result) error {
	if r.IP == nil {
		return nil
	}
	// The stored timestamp (PostgreSQL microsecond precision), canonical address and both neighbours, in one read.
	stored, err := locate(ctx, tx, node, r.ID)
	if err != nil {
		return err
	}
	if err = bumpAddressStats(ctx, tx, node, stored.ip, stored.ts, r); err != nil {
		return err
	}
	if err = w.resolveAndLink(ctx, tx, node, r.ID, stored.ip); err != nil {
		return err
	}
	if err = repairBoundaries(ctx, tx, node, r.ID, stored); err != nil {
		return err
	}
	return w.signalChange(ctx, tx, node, r.ID, stored)
}

// repairBoundaries rewrites the inserted sample's boundary and, for a late arrival, its successor's.
func repairBoundaries(ctx context.Context, tx pgx.Tx, node, id string, stored placement) error {
	// A predecessor with the same address and no history row for this result makes the delete a no-op.
	if stored.before == nil || stored.before.ip != stored.ip || stored.hasHistory {
		if err := setBoundary(ctx, tx, node, id, stored.ip, stored.before); err != nil {
			return err
		}
	}
	if stored.after == nil {
		return nil
	}
	return setBoundary(ctx, tx, node, stored.after.id, stored.after.ip, &position{id: id, ip: stored.ip})
}

// signalChange records a change only for the newest sample whose address differs from its predecessor.
func (w *Watcher) signalChange(ctx context.Context, tx pgx.Tx, node, id string, stored placement) error {
	if stored.after != nil {
		w.logger().InfoContext(ctx, "late IP observation reconciled without change signal", "node_id", node, "result_id", id)
		return nil
	}
	if stored.before == nil || stored.before.ip == stored.ip {
		return nil
	}
	// The outbox survives restarts; a notification only wakes the consumer. Both
	// become visible at commit, and neither survives a rolled-back result.
	if _, err := tx.Exec(ctx, `INSERT INTO ip_change_signals(result_id,node_id,ts,from_ip,to_ip) VALUES ($1,$2,$3,$4,$5)`, id, node, stored.ts, stored.before.ip, stored.ip); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT pg_notify('ip_changed',$1)`, id)
	return err
}

func bumpAddressStats(ctx context.Context, tx pgx.Tx, node, ip string, ts time.Time, r agentapi.Result) error {
	_, err := tx.Exec(ctx, `INSERT INTO node_ip_addresses(node_id,ip,tests,first_seen,last_seen,speed_tests,down_sum,up_sum)
 VALUES ($1,$2,1,$3,$3,CASE WHEN $4 THEN 1 ELSE 0 END,CASE WHEN $4 THEN $5::numeric ELSE 0 END,CASE WHEN $4 THEN $6::numeric ELSE 0 END)
 ON CONFLICT(node_id,ip) DO UPDATE SET tests=node_ip_addresses.tests+1,
	first_seen=least(node_ip_addresses.first_seen,EXCLUDED.first_seen), last_seen=greatest(node_ip_addresses.last_seen,EXCLUDED.last_seen),
	speed_tests=node_ip_addresses.speed_tests+EXCLUDED.speed_tests, down_sum=node_ip_addresses.down_sum+EXCLUDED.down_sum, up_sum=node_ip_addresses.up_sum+EXCLUDED.up_sum`,
		node, ip, ts, r.Status != "failed", r.Down, r.Up)
	return err
}

func cachedLocation(ctx context.Context, db agentapi.QueryRower, ip string) (geo.Location, bool, bool, error) {
	var raw []byte
	var lookedUp, linked bool
	var source string
	var lookedUpAt time.Time
	err := db.QueryRow(ctx, `SELECT geo,looked_up_at IS NOT NULL,isp_id IS NOT NULL,source,COALESCE(looked_up_at,now()) FROM ip_addresses WHERE ip=$1::inet`, ip).
		Scan(&raw, &lookedUp, &linked, &source, &lookedUpAt)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !lookedUp {
		return geo.Location{}, false, linked, nil
	}
	if err != nil {
		return geo.Location{}, false, false, err
	}
	var location geo.Location
	if err := json.Unmarshal(raw, &location); err != nil {
		return geo.Location{}, false, false, errors.New("invalid cached geolocation")
	}
	location.AgeDays = max(0, int(time.Since(lookedUpAt).Hours()/24))
	location.QualityScore = geo.QualityScore(location, source, location.AgeDays)
	return location, true, linked, nil
}

func (w *Watcher) resolveAndLink(ctx context.Context, tx pgx.Tx, node, resultID, ip string) error {
	if res, ok := resolutionFrom(ctx); ok {
		return w.applyResolution(ctx, tx, node, resultID, ip, res)
	}
	return w.resolveInsideTransaction(ctx, tx, node, resultID, ip)
}

func (w *Watcher) resolveInsideTransaction(ctx context.Context, tx pgx.Tx, node, resultID, ip string) error {
	cached, found, linked, err := cachedLocation(ctx, tx, ip)
	if err != nil {
		return err
	}
	if found && linked && cached.QualityScore >= geo.QualityThreshold {
		return isp.LinkResult(ctx, tx, resultID, node, ip)
	}
	return w.lookupAndLink(ctx, tx, node, resultID, ip)
}

func (w *Watcher) lookupAndLink(ctx context.Context, tx pgx.Tx, node, resultID, ip string) error {
	if err := isp.LockAddress(ctx, tx, ip); err != nil {
		return err
	}
	location, err := w.resolver(geo.NewPostgresCache(tx), ip).Lookup(ctx, ip)
	if err != nil {
		return w.unresolved(ctx, tx, node, resultID, ip, err)
	}
	return linkResolved(ctx, tx, resultID, node, ip, location)
}

// LookupAddress resolves ip before the ingest transaction. A warm, linked,
// good-quality address is only read, which replaces the same read the watcher
// used to do inside the transaction. Anything else is resolved in memory and
// carried on the context; the transaction writes it, or records the address
// unresolved so a later attempt can try again.
func (w *Watcher) LookupAddress(ctx context.Context, db agentapi.QueryRower, resultID, ip string) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, noRelease, err
	}
	res, release, err := w.prepareAddress(ctx, db, resultID, ip)
	if err != nil {
		release()
		return ctx, noRelease, err
	}
	return context.WithValue(ctx, resolutionKey{}, res), release, nil
}

func noRelease() {}

// prepareAddress returns a release the caller runs once the outcome is no longer
// needed: after the ingest transaction ends, or at once on error.
func (w *Watcher) prepareAddress(ctx context.Context, db agentapi.QueryRower, resultID, ip string) (resolution, func(), error) {
	warm, err := addressIsWarm(ctx, db, ip)
	if err != nil || warm {
		return resolution{warm: warm}, noRelease, err
	}
	stored, err := resultStored(ctx, db, resultID)
	if err != nil || stored {
		// A stored result needs no lookup. If it is deleted before insert, the
		// address takes the not-found soft path and a later result retries.
		return resolution{err: geo.ErrNotFound}, noRelease, err
	}
	res, release, err := w.lookupOutside(ctx, db, ip)
	if ctx.Err() != nil {
		return resolution{}, release, ctx.Err()
	}
	res, err = soften(res, err)
	return res, release, err
}

// resultStored reports only whether resultID already exists, on the cold path.
// The transaction still decides ownership, conflict and identity, so a replay
// answers exactly as before but spends no provider quota on an unused answer.
func resultStored(ctx context.Context, db agentapi.QueryRower, resultID string) (bool, error) {
	var stored bool
	err := db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM results WHERE id=$1)`, resultID).Scan(&stored)
	return stored, err
}

func addressIsWarm(ctx context.Context, db agentapi.QueryRower, ip string) (bool, error) {
	cached, found, linked, err := cachedLocation(ctx, db, ip)
	if err != nil || !found || !linked {
		return false, err
	}
	return cached.QualityScore >= geo.QualityThreshold, nil
}

func soften(res resolution, err error) (resolution, error) {
	if hardLookup(err) {
		return resolution{}, err
	}
	if err != nil {
		return resolution{err: err}, nil
	}
	return res, nil
}

func hardLookup(err error) bool {
	if err == nil || errors.Is(err, geo.ErrBudgetExhausted) || errors.Is(err, geo.ErrNotFound) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

// lookupSlot is one per-address flight. refs counts the lookup goroutine and every
// client that has not released; the slot leaves the map only when refs is zero, so
// an answer stays shared until the transactions using it commit or roll back.
type lookupSlot struct {
	done chan struct{}
	refs int
	res  resolution
	err  error
}

func (w *Watcher) lookupOutside(ctx context.Context, db agentapi.QueryRower, ip string) (resolution, func(), error) {
	key, err := canonicalIP(ip)
	if err != nil {
		return resolution{}, noRelease, err
	}
	slot, leader := w.startLookup(key)
	release := w.releaser(key, slot)
	if leader {
		go w.completeLookup(slot, db, ip, key)
	}
	select {
	case <-ctx.Done():
		return resolution{}, release, ctx.Err()
	case <-slot.done:
		return slot.res, release, slot.err
	}
}

func canonicalIP(ip string) (string, error) {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return "", geo.ErrInvalidIP
	}
	return parsed.String(), nil
}

func (w *Watcher) startLookup(key string) (*lookupSlot, bool) {
	w.lookupMu.Lock()
	defer w.lookupMu.Unlock()
	if w.inflight == nil {
		w.inflight = map[string]*lookupSlot{}
	}
	if slot, ok := w.inflight[key]; ok {
		slot.refs++
		return slot, false
	}
	// One reference for the caller and one for the lookup goroutine.
	slot := &lookupSlot{done: make(chan struct{}), refs: 2}
	w.inflight[key] = slot
	return slot, true
}

// completeLookup may lead right after a released flight committed past this
// client's warm read; lookupFresh reads the cache first and reuses that commit.
func (w *Watcher) completeLookup(slot *lookupSlot, db agentapi.QueryRower, ip, key string) {
	defer w.releaseSlot(key, slot)
	defer close(slot.done)
	// Detached from the request: a peer still waiting can use the answer, and
	// the caller that disconnected writes nothing because it never opens a transaction.
	ctx, cancel := context.WithTimeout(context.Background(), w.lookupDeadline())
	defer cancel()
	slot.res, slot.err = w.lookupFresh(ctx, db, ip)
}

func (w *Watcher) releaser(key string, slot *lookupSlot) func() {
	var once sync.Once
	return func() { once.Do(func() { w.releaseSlot(key, slot) }) }
}

func (w *Watcher) releaseSlot(key string, slot *lookupSlot) {
	w.lookupMu.Lock()
	defer w.lookupMu.Unlock()
	slot.refs--
	if slot.refs == 0 && w.inflight[key] == slot {
		delete(w.inflight, key)
	}
}

func (w *Watcher) lookupDeadline() time.Duration {
	timeout := w.Providers.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	providers := len(w.Fallbacks)
	if providers < 1 {
		providers = 1
	}
	return time.Duration(providers) * timeout
}

func (w *Watcher) lookupFresh(ctx context.Context, db agentapi.QueryRower, ip string) (resolution, error) {
	staged := &stagingCache{read: geo.NewPostgresCache(readOnlyDB{db: db}), ip: ip}
	location, err := w.resolver(staged, ip).Lookup(ctx, ip)
	if err != nil {
		return resolution{}, err
	}
	return resolution{location: location, staged: staged.staged, source: staged.source}, nil
}

func (w *Watcher) resolver(cache geo.Cache, ip string) *geo.Resolver {
	return geo.NewResolver(boundCache{Cache: cache, ip: ip}, w.Offline, w.Fallbacks...).
		WithPurpose(budget.Background).WithHighValue(true).WithConsensus(w.Consensus, w.Logger)
}

func (w *Watcher) applyResolution(ctx context.Context, tx pgx.Tx, node, resultID, ip string, res resolution) error {
	if res.warm {
		return isp.LinkResult(ctx, tx, resultID, node, ip)
	}
	if res.err != nil {
		return w.unresolved(ctx, tx, node, resultID, ip, res.err)
	}
	return persistAndLink(ctx, tx, resultID, node, ip, res)
}

func (w *Watcher) unresolved(ctx context.Context, tx pgx.Tx, node, resultID, ip string, err error) error {
	if hardLookup(err) {
		return err
	}
	w.logger().InfoContext(ctx, lookupMessage(err), "node_id", node, "result_id", resultID)
	return isp.LinkResult(ctx, tx, resultID, node, ip)
}

func lookupMessage(err error) string {
	if errors.Is(err, geo.ErrBudgetExhausted) {
		return "public IP location lookup deferred until provider quota is available"
	}
	return "public IP location unavailable"
}

func persistAndLink(ctx context.Context, tx pgx.Tx, resultID, node, ip string, res resolution) error {
	if err := isp.LockAddress(ctx, tx, ip); err != nil {
		return err
	}
	location, err := mergeStaged(ctx, tx, ip, res)
	if err != nil {
		return err
	}
	return linkResolved(ctx, tx, resultID, node, ip, location)
}

// mergeStaged writes the staged answer under the address lock and returns the
// location the cache actually holds. A concurrent writer may have stored a
// stronger identity while the provider was running; linking must follow the
// merged row, never the stale staging result.
func mergeStaged(ctx context.Context, tx pgx.Tx, ip string, res resolution) (geo.Location, error) {
	if !res.staged {
		return res.location, nil
	}
	location, _, err := (boundCache{Cache: geo.NewPostgresCache(tx), ip: ip}).Merge(ctx, ip, res.location, res.source)
	return location, err
}

func linkResolved(ctx context.Context, tx pgx.Tx, resultID, node, ip string, location geo.Location) error {
	if _, err := isp.LinkAddressWithCredit(ctx, tx, ip, location.ASN, location.Organisation, dbipCredited(location)); err != nil {
		return err
	}
	return isp.LinkResult(ctx, tx, resultID, node, ip)
}

// dbipCredited reports whether DB-IP supplied the ASN or organisation used for the ISP.
func dbipCredited(l geo.Location) bool {
	return l.FieldSources.ASN == "db-ip" || l.FieldSources.Organisation == "db-ip"
}

type resolutionKey struct{}

type resolution struct {
	warm     bool
	staged   bool
	location geo.Location
	source   string
	err      error
}

func resolutionFrom(ctx context.Context) (resolution, bool) {
	res, ok := ctx.Value(resolutionKey{}).(resolution)
	return res, ok
}

// stagingCache remembers a successful lookup and refuses to write it. The ingest
// transaction persists that answer, so an abandoned request or a rolled-back
// result leaves no geolocation behind.
type stagingCache struct {
	read   geo.Cache
	ip     string
	staged bool
	source string
}

func (c *stagingCache) Get(ctx context.Context, _ string) (geo.Location, string, bool, error) {
	if c.read == nil {
		return geo.Location{}, "", false, nil
	}
	return c.read.Get(ctx, c.ip)
}

func (c *stagingCache) Put(ctx context.Context, ip string, location geo.Location, source string) error {
	_, _, err := c.Merge(ctx, ip, location, source)
	return err
}

func (c *stagingCache) Merge(_ context.Context, _ string, location geo.Location, source string) (geo.Location, string, error) {
	c.staged = true
	c.source = source
	return location, source, nil
}

// readOnlyDB serves cache reads. Begin and Exec fail so a lookup cannot commit
// geolocation on the pool before the ingest transaction.
type readOnlyDB struct{ db agentapi.QueryRower }

func (d readOnlyDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return d.db.QueryRow(ctx, sql, args...)
}

func (readOnlyDB) Begin(context.Context) (pgx.Tx, error) {
	return nil, errors.New("geolocation lookup cannot open a transaction")
}

func (readOnlyDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("geolocation lookup cannot write")
}

func (w *Watcher) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}
