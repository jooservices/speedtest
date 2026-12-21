// Package ipwatch maintains measurement-ordered public-IP history atomically
// with result ingestion. It implements agentapi.ResultHook.
package ipwatch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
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
}

// placementQuery reads the stored row (PostgreSQL microsecond ts, canonical host(ip)) and both neighbours in one
// statement. $1 is the result and $2 the node in every probe. Each LATERAL probe is a strict (ts,id) row comparison,
// so equal timestamps are ordered by UUID, and it can use the partial (node_id,ts,id) timeline index; the planner
// still chooses the actual plan.
const placementQuery = `SELECT r.ts,host(r.ip),b.id::text,host(b.ip),a.id::text,host(a.ip) FROM results r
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
	if err := tx.QueryRow(ctx, placementQuery, id, node).Scan(&p.ts, &p.ip, &beforeID, &beforeIP, &afterID, &afterIP); err != nil {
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
	if err := setBoundary(ctx, tx, node, id, stored.ip, stored.before); err != nil || stored.after == nil {
		return err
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

func cachedLocation(ctx context.Context, tx pgx.Tx, ip string) (geo.Location, bool, bool, error) {
	var raw []byte
	var lookedUp, linked bool
	var source string
	var lookedUpAt time.Time
	err := tx.QueryRow(ctx, `SELECT geo,looked_up_at IS NOT NULL,isp_id IS NOT NULL,source,COALESCE(looked_up_at,now()) FROM ip_addresses WHERE ip=$1::inet`, ip).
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
	cached, found, linked, err := cachedLocation(ctx, tx, ip)
	if err != nil {
		return err
	}
	if found && linked && cached.QualityScore >= geo.QualityThreshold {
		return isp.LinkResult(ctx, tx, resultID, node, ip)
	}
	if err := isp.LockAddress(ctx, tx, ip); err != nil {
		return err
	}
	resolver := geo.NewResolver(boundCache{Cache: geo.NewPostgresCache(tx), ip: ip}, w.Offline, w.Fallbacks...).
		WithPurpose(budget.Background).WithHighValue(true).WithConsensus(w.Consensus, w.Logger)
	location, err := resolver.Lookup(ctx, ip)
	if err != nil {
		switch {
		case errors.Is(err, geo.ErrBudgetExhausted):
			w.logger().InfoContext(ctx, "public IP location lookup deferred until provider quota is available", "node_id", node, "result_id", resultID)
		case !errors.Is(err, geo.ErrNotFound):
			return err
		default:
			w.logger().InfoContext(ctx, "public IP location unavailable", "node_id", node, "result_id", resultID)
		}
		return isp.LinkResult(ctx, tx, resultID, node, ip)
	}
	if _, err = isp.LinkAddressWithCredit(ctx, tx, ip, location.ASN, location.Organisation, dbipCredited(location)); err != nil {
		return err
	}
	return isp.LinkResult(ctx, tx, resultID, node, ip)
}

// dbipCredited reports whether DB-IP supplied the ASN or organisation used for the ISP.
func dbipCredited(l geo.Location) bool {
	return l.FieldSources.ASN == "db-ip" || l.FieldSources.Organisation == "db-ip"
}

func (w *Watcher) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}
