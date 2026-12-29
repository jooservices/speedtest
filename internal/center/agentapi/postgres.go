package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/release"
	"github.com/jooservices/speedtest/internal/center/schedules"
)

// ResultHook runs after insertion in the same transaction. Implementations must
// use tx so a hook failure rolls back the result too. Replays never invoke it.
// IP history and alert hooks must preserve this transactional/replay contract.
type ResultHook interface {
	AfterResultStored(context.Context, pgx.Tx, string, Result) error
}

// ResultBatchPreparer attaches immutable request-scoped state shared by a batch.
type ResultBatchPreparer interface {
	PrepareResultBatch(context.Context, string, []Result) (context.Context, error)
}

// QueryRower is the pool read path used to resolve an address before a transaction.
// The lookup must not write through it; the ingest transaction owns every write.
type QueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// AddressLookup resolves one public address before the ingest transaction opens.
// resultID lets a replay skip a cold provider call; ingest still validates it.
// The returned context carries that outcome to AfterResultStored. On success the
// caller must call release once, after its transaction commits or rolls back, so
// concurrent ingests of the address share the outcome until it is committed. A
// non-nil error means the lookup already released and the caller must not open a
// transaction: the request was abandoned, or the failure cannot be recorded and retried.
type AddressLookup interface {
	LookupAddress(ctx context.Context, db QueryRower, resultID, ip string) (context.Context, func(), error)
}

// EventPublisher records agent lifecycle notifications in the supplied transaction.
type EventPublisher interface {
	PublishEventTx(context.Context, pgx.Tx, string, string, map[string]string) error
}

// ResultHookChain runs hooks in order within the ingestion transaction. A hook
// failure prevents later hooks and rolls back the result and earlier hook work.
type ResultHookChain []ResultHook

func (hooks ResultHookChain) AfterResultStored(ctx context.Context, tx pgx.Tx, node string, result Result) error {
	for _, hook := range hooks {
		if hook == nil {
			continue
		}
		if err := hook.AfterResultStored(ctx, tx, node, result); err != nil {
			return err
		}
	}
	return nil
}

func (hooks ResultHookChain) PrepareResultBatch(ctx context.Context, node string, results []Result) (context.Context, error) {
	for _, hook := range hooks {
		if preparer, ok := hook.(ResultBatchPreparer); ok {
			prepared, err := preparer.PrepareResultBatch(ctx, node, results)
			if err != nil {
				return ctx, err
			}
			ctx = prepared
		}
	}
	return ctx, nil
}

func (hooks ResultHookChain) LockResultEvaluation(ctx context.Context, tx pgx.Tx) (context.Context, error) {
	for _, hook := range hooks {
		if locker, ok := hook.(ResultLocker); ok {
			prepared, err := locker.LockResultEvaluation(ctx, tx)
			if err != nil {
				return ctx, err
			}
			ctx = prepared
		}
	}
	return ctx, nil
}

func (hooks ResultHookChain) LookupAddress(ctx context.Context, db QueryRower, resultID, ip string) (context.Context, func(), error) {
	for _, hook := range hooks {
		lookup, ok := hook.(AddressLookup)
		if hook == nil || !ok {
			continue
		}
		return lookup.LookupAddress(ctx, db, resultID, ip)
	}
	return ctx, func() {}, nil
}

type Database interface {
	Begin(context.Context) (pgx.Tx, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type Postgres struct {
	Releases *release.Catalog
	Pool     Database
	Hook     ResultHook
	Events   EventPublisher
}

func (s *Postgres) PrepareResultBatch(ctx context.Context, node string, results []Result) (context.Context, error) {
	if preparer, ok := s.Hook.(ResultBatchPreparer); ok {
		return preparer.PrepareResultBatch(ctx, node, results)
	}
	return ctx, nil
}

func jsonValue(value any) any {
	if value == nil {
		return nil
	}
	data, _ := json.Marshal(value)
	if string(data) == "null" {
		return nil
	}
	return string(data)
}

var resultColumns = [...]string{
	"id", "node_id", "ts", "status", "down_mbps", "up_mbps", "ping_ms", "jitter_ms", "down_latency_ms", "up_latency_ms",
	"loss_percent", "server_id", "ip", "threads", "bytes_down", "bytes_up", "duration_seconds", "error", "manual", "raw",
	"loaded_down", "loaded_up", "server", "engine_isp", "engine_result_id", "engine_result_url", "engine_ip", "warnings", "engine",
	"pinned_server_id_at_test", "server_selection_known", "failure_class", "slot_revision", "slot_minute",
}

// resultInsertQuery stamps received_at with the server clock only at the real
// insert. Replays never compare it, so a retry keeps the original arrival time.
var resultInsertQuery = func() string {
	placeholders := make([]string, len(resultColumns))
	for i := range placeholders {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}
	return "INSERT INTO results (" + strings.Join(resultColumns[:], ",") + ",received_at) VALUES (" +
		strings.Join(placeholders, ",") + ",clock_timestamp()) ON CONFLICT(id) DO NOTHING"
}()

func (r Result) values(node string) []any {
	ts, _ := time.Parse(time.RFC3339Nano, r.TS)
	class := r.FailureClass
	if class == "" {
		class = "other"
	}
	// Slot evidence is stored for failures too; parsing already rejected manual slots.
	var slotRevision *string
	var slotMinute *int64
	if r.Slot != nil {
		slotRevision, slotMinute = &r.Slot.Revision, &r.Slot.Minute
	}
	return []any{r.ID, node, ts, r.Status, r.Down, r.Up, r.Ping, r.Jitter, r.DLat, r.ULat, r.Loss, r.ServerID, r.IP, r.Threads, r.BytesDown, r.BytesUp, r.Duration, r.Error, r.Manual, jsonValue(r.Raw), jsonValue(r.LoadedDown), jsonValue(r.LoadedUp), jsonValue(r.Server), r.EngineISP, r.EngineResultID, r.EngineResultURL, r.EngineIP, jsonValue(r.Warnings), resultEngine(r.Engine), r.PinnedServerID, r.ServerSelectionKnown, class, slotRevision, slotMinute}
}

// The nested Server is replaced with a modified copy and never mutated in
// place. Keep the original request intact for replays after catalog changes.
func applyResolvedServerID(result *Result, value *int) {
	if value == nil {
		return
	}
	if result.Server.ID != nil && *result.Server.ID != *value {
		return
	}
	id := *value
	serverCopy := *result.Server
	serverCopy.ID = &id
	result.ServerID = &id
	result.Server = &serverCopy
}

// UniqueCatalogServerID returns the ID of the only catalog entry for the node engine that matches the reported
// endpoint, or the host when no endpoint is reported. It only reads; nil means no unique match.
func UniqueCatalogServerID(ctx context.Context, tx pgx.Tx, node, engine, endpoint, host string) (*int64, error) {
	var id *int64
	err := tx.QueryRow(ctx, `SELECT CASE WHEN count(*)=1 THEN min(server_id) END FROM (
		SELECT (entry->>'id')::bigint AS server_id FROM node_engine_servers
		CROSS JOIN LATERAL jsonb_array_elements(servers) AS entry
		WHERE node_id=$1 AND engine=$2 AND (
			($3<>'' AND entry->>'endpoint'=$3) OR
			($3='' AND lower(entry->>'host')=lower($4))
		)
	) matches`, node, resultEngine(engine), endpoint, host).Scan(&id)
	return id, err
}

// serverIDLookupNeeded is the single predicate for "may resolveMissingServerID query the catalog".
func serverIDLookupNeeded(result *Result) bool {
	return result.ServerID == nil &&
		result.Server != nil &&
		result.Server.Host != "" &&
		result.Server.ID == nil
}

func resolveMissingServerID(ctx context.Context, tx pgx.Tx, node string, result *Result) error {
	if !serverIDLookupNeeded(result) {
		return nil
	}
	id, err := UniqueCatalogServerID(ctx, tx, node, result.Engine, result.Server.Endpoint, result.Server.Host)
	// results.server_id is a positive integer column: a legacy or manual catalog ID outside 1..MaxInt32 is ignored.
	if err != nil || id == nil || *id < 1 || *id > math.MaxInt32 {
		return err
	}
	serverID := int(*id)
	applyResolvedServerID(result, &serverID)
	return nil
}

func alignServerIdentityWithStoredResult(ctx context.Context, tx pgx.Tx, node string, result *Result) error {
	if result.Server == nil || result.Server.Host == "" {
		return nil
	}
	var owner string
	var serverID *int
	var endpoint, host *string
	err := tx.QueryRow(ctx, `SELECT node_id::text,server_id,server->>'endpoint',server->>'host' FROM results WHERE id=$1`, result.ID).Scan(&owner, &serverID, &endpoint, &host)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && owner != node {
		return nil
	}
	if err != nil {
		return err
	}
	if result.Server.Endpoint != "" && endpoint != nil && *endpoint == result.Server.Endpoint ||
		result.Server.Endpoint == "" && host != nil && strings.EqualFold(*host, result.Server.Host) {
		applyResolvedServerID(result, serverID)
	}
	return nil
}

func resultReplayMatches(ctx context.Context, tx pgx.Tx, node string, result *Result, alignServer bool) (bool, error) {
	if alignServer {
		if err := alignServerIdentityWithStoredResult(ctx, tx, node, result); err != nil {
			return false, err
		}
	}
	args := result.values(node)
	comparisons := make([]string, len(resultColumns))
	for i, column := range resultColumns {
		parameter := fmt.Sprintf("$%d", i+1)
		comparisons[i] = column + " IS NOT DISTINCT FROM " + parameter
		if column == "failure_class" && result.classOmitted {
			comparisons[i] = "(" + comparisons[i] + fmt.Sprintf(" OR (failure_class = 'other' AND $%d::boolean))", len(resultColumns)+1)
		}
	}
	var identical bool
	if result.classOmitted {
		args = append(args, true)
	}
	err := tx.QueryRow(ctx, "SELECT "+strings.Join(comparisons, " AND ")+" FROM results WHERE id=$1", args...).Scan(&identical)
	return identical, err
}

func (s *Postgres) SaveResult(ctx context.Context, node string, r Result) (bool, error) {
	ctx, release, err := s.lookupAddress(ctx, r.ID, r.IP)
	if err != nil {
		return false, err
	}
	// Runs after commit or rollback, so a concurrent ingest of the same address
	// keeps sharing this lookup until its answer is visible in the cache.
	defer release()
	return s.saveNewResult(ctx, node, r)
}

// lookupAddress runs a provider lookup before any transaction. An abandoned
// request or a hard failure returns here, so neither opens a transaction.
func (s *Postgres) lookupAddress(ctx context.Context, id string, ip *string) (context.Context, func(), error) {
	if ip == nil || s.Hook == nil {
		return ctx, func() {}, nil
	}
	lookup, ok := s.Hook.(AddressLookup)
	if !ok {
		return ctx, func() {}, nil
	}
	ctx, release, err := lookup.LookupAddress(ctx, s.Pool, id, *ip)
	if release == nil {
		release = func() {}
	}
	return ctx, release, err
}

// ResultLocker is implemented by result hooks whose AfterResultStored takes
// transaction-wide locks. It runs inside the ingest transaction before the node
// row lock, so ingestion takes locks in the order shared with budget changes,
// owner schedule writers and pending heartbeats: results table, budget
// evaluation, node row. The returned context is passed to AfterResultStored.
type ResultLocker interface {
	LockResultEvaluation(ctx context.Context, tx pgx.Tx) (context.Context, error)
}

func (s *Postgres) lockResultEvaluation(ctx context.Context, tx pgx.Tx) (context.Context, error) {
	locker, ok := s.Hook.(ResultLocker)
	if !ok {
		return ctx, nil
	}
	next, err := locker.LockResultEvaluation(ctx, tx)
	if next == nil {
		next = ctx
	}
	return next, err
}

func (s *Postgres) saveNewResult(ctx context.Context, node string, r Result) (bool, error) {
	// Captured before server resolution mutates r, so a replay compares the original identity.
	original := r
	serverIdentityMissing := r.ServerID == nil && r.Server != nil && r.Server.Host != ""
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Hook locks precede the node row lock: results, budget evaluation, node.
	if ctx, err = s.lockResultEvaluation(ctx, tx); err != nil {
		return false, err
	}
	inserted, err := insertResult(ctx, tx, node, &r)
	if err != nil || !inserted {
		return duplicatedResult(ctx, tx, node, &original, serverIdentityMissing, err)
	}
	if err = s.runResultHook(ctx, tx, node, r); err != nil {
		return false, err
	}
	return false, tx.Commit(ctx)
}

const (
	nodeLockQuery      = `SELECT id FROM nodes WHERE id=$1 FOR NO KEY UPDATE`
	resultAddressQuery = `INSERT INTO ip_addresses(ip) VALUES ($1) ON CONFLICT DO NOTHING`
)

func insertResult(ctx context.Context, tx pgx.Tx, node string, r *Result) (bool, error) {
	// No catalog lookup can occur, so the statements are fixed: lock, optional IP ensure, INSERT.
	if !serverIDLookupNeeded(r) {
		return insertResultPipelined(ctx, tx, node, r)
	}
	// Serialize all per-node evaluation, including failures whose IP is unknown.
	// The lock follows the hook's ResultLocker locks and precedes address locks
	// to avoid ingestion deadlocks.
	if _, err := tx.Exec(ctx, nodeLockQuery, node); err != nil {
		return false, err
	}
	if err := ensureResultAddress(ctx, tx, r.IP); err != nil {
		return false, err
	}
	if err := resolveMissingServerID(ctx, tx, node, r); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, resultInsertQuery, r.values(node)...)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// insertResultPipelined sends the same statements, in the same order, in one pgx.Batch.
// The server executes them in order and skips the rest after the first error, which
// aborts the tx exactly as the sequential path does. The batch is always drained
// and closed before returning so duplicatedResult and Rollback can use the connection.
func insertResultPipelined(ctx context.Context, tx pgx.Tx, node string, r *Result) (inserted bool, err error) {
	batch := &pgx.Batch{}
	batch.Queue(nodeLockQuery, node)
	if r.IP != nil {
		batch.Queue(resultAddressQuery, r.IP)
	}
	batch.Queue(resultInsertQuery, r.values(node)...)
	results := tx.SendBatch(ctx, batch)
	defer func() {
		if closeErr := results.Close(); err == nil && closeErr != nil {
			inserted, err = false, closeErr
		}
	}()
	for i := 1; i < batch.Len(); i++ {
		if _, err = results.Exec(); err != nil {
			return false, err
		}
	}
	tag, err := results.Exec()
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func ensureResultAddress(ctx context.Context, tx pgx.Tx, ip *string) error {
	if ip == nil {
		return nil
	}
	_, err := tx.Exec(ctx, resultAddressQuery, ip)
	return err
}

func duplicatedResult(ctx context.Context, tx pgx.Tx, node string, r *Result, serverIdentityMissing bool, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	// A new READ COMMITTED statement sees a concurrent insert after ON CONFLICT
	// waits for it. Compare every stored field, never return foreign row data.
	identical, compareErr := resultReplayMatches(ctx, tx, node, r, serverIdentityMissing)
	if compareErr != nil {
		return false, compareErr
	}
	if !identical {
		return false, ErrConflict
	}
	return true, nil
}

func (s *Postgres) runResultHook(ctx context.Context, tx pgx.Tx, node string, r Result) error {
	if s.Hook == nil {
		return nil
	}
	return s.Hook.AfterResultStored(ctx, tx, node, r)
}

type pgxPoolAcquirer interface {
	AcquireFunc(context.Context, func(*pgxpool.Conn) error) error
}

func (s *Postgres) acquireConfigQueryRow(ctx context.Context, acquireStage string, fn func(QueryRower) error) error {
	pool, ok := s.Pool.(pgxPoolAcquirer)
	if !ok {
		return fn(s.Pool)
	}
	called := false
	err := pool.AcquireFunc(ctx, func(conn *pgxpool.Conn) error {
		called = true
		return fn(conn)
	})
	if err != nil && !called {
		return atStage(acquireStage, err)
	}
	return err
}

func (s *Postgres) Config(ctx context.Context, node string) (map[string]any, error) {
	var id, name, iface string
	var down, up float64
	var threads, interval, offset int
	var server *int
	var source *string
	var enabled, autoUpdate bool
	var revision, scheduleRevision int64
	var settings, engineSchedules []byte
	var primary string
	err := s.acquireConfigQueryRow(ctx, StageConfigAcquire, func(db QueryRower) error {
		queryErr := db.QueryRow(ctx, `SELECT n.id::text,n.name,n.expected_down_mbps,n.expected_up_mbps,n.threads,n.server_id,n.binding_interface,host(n.binding_source_ip),n.auto_update,n.config_revision,s.interval_minutes,s.offset_minutes,(s.enabled AND n.enabled),(SELECT sum(e.revision) FROM engine_schedules e WHERE e.node_id=n.id),
 COALESCE((SELECT jsonb_object_agg(key,value) FROM settings WHERE key IN ('quietStart','quietEnd','timezone','agentRelease') AND value IS NOT NULL), '{}'::jsonb),n.primary_engine,
 (SELECT jsonb_agg(jsonb_build_object('engine',e.engine,'interval',e.interval_minutes,'offset',e.offset_minutes,'enabled',e.enabled AND n.enabled,
   'serverId',COALESCE(to_jsonb(ns.pinned_server_id),'"auto"'::jsonb)) ORDER BY e.engine)
   FROM engine_schedules e LEFT JOIN node_engine_servers ns ON ns.node_id=e.node_id AND ns.engine=e.engine WHERE e.node_id=n.id)
 FROM nodes n JOIN engine_schedules s ON s.node_id=n.id AND s.engine=n.primary_engine WHERE n.id=$1`, node).Scan(&id, &name, &down, &up, &threads, &server, &iface, &source, &autoUpdate, &revision, &interval, &offset, &enabled, &scheduleRevision, &settings, &primary, &engineSchedules)
		if errors.Is(queryErr, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if queryErr != nil {
			return atStage(StageConfigQuery, queryErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	defaults := map[string]any{"quietStart": "", "quietEnd": "", "timezone": "UTC", "agentRelease": nil}
	if err = json.Unmarshal(settings, &defaults); err != nil {
		return nil, atStage(StageConfigDecode, err)
	}
	if defaults["agentRelease"] == nil && s.Releases != nil {
		var agent string
		err := s.acquireConfigQueryRow(ctx, StageReleaseAcquire, func(db QueryRower) error {
			if queryErr := db.QueryRow(ctx, `SELECT agent FROM nodes WHERE id=$1`, node).Scan(&agent); queryErr != nil {
				return atStage(StageReleaseLookup, queryErr)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if advertised := s.Releases.Advertisement(agent); advertised != nil {
			defaults["agentRelease"] = advertised
		}
	}
	var serverValue any = "auto"
	if server != nil {
		serverValue = *server
	}
	return map[string]any{"revision": fmt.Sprintf("%d.%d", revision, scheduleRevision), "schedules": json.RawMessage(engineSchedules), "serverSelectionSnapshots": true, "slotEvidence": true, "name": name, "expectedDown": down, "expectedUp": up,
		"schedule": map[string]any{"interval": interval, "offset": offset, "enabled": enabled},
		"quiet":    map[string]any{"quietStart": defaults["quietStart"], "quietEnd": defaults["quietEnd"], "timezone": defaults["timezone"]},
		"engine":   primary, "threads": threads, "server": serverValue, "binding": map[string]any{"iface": iface, "sourceIp": source}, "autoUpdate": autoUpdate, "release": defaults["agentRelease"]}, nil
}

func (s *Postgres) Heartbeat(ctx context.Context, node string, h Heartbeat) (time.Time, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	received, err := recordHeartbeat(ctx, tx, node, h)
	if err != nil {
		return time.Time{}, err
	}
	if err := s.publishReleaseEvents(ctx, tx, node, h.Agent); err != nil {
		return time.Time{}, err
	}
	return received, tx.Commit(ctx)
}

// heartbeatSQL is the lock-free fast path for a node with no pending engine marker. It returns
// no row for a missing node or a node with a pending marker; both fall back to pendingHeartbeatSQL.
const heartbeatSQL = `UPDATE nodes SET last_seen_at=clock_timestamp(),agent=$2,
 installed_engines=COALESCE($3::text[],installed_engines)
 WHERE id=$1 AND pending_default_engine IS NULL
 RETURNING last_seen_at`

// pendingHeartbeatSQL records the heartbeat under the node row lock and returns the marker as locked,
// so concurrent or replayed heartbeats consume it at most once.
const pendingHeartbeatSQL = `UPDATE nodes SET last_seen_at=clock_timestamp(),agent=$2,
 installed_engines=COALESCE($3::text[],installed_engines)
 WHERE id=$1
 RETURNING last_seen_at,pending_default_engine`

// consumePendingSQL clears the new-node marker; the caller already holds the node row lock.
const consumePendingSQL = `UPDATE nodes SET pending_default_engine=NULL WHERE id=$1`

// recordHeartbeat tries the lock-free fast path first and only takes the budget lock when it finds
// no row. Slot evidence is recorded under the node row lock taken by the heartbeat update, in the
// caller's transaction, so it commits or rolls back together with the heartbeat and the marker.
func recordHeartbeat(ctx context.Context, tx pgx.Tx, node string, h Heartbeat) (time.Time, error) {
	var received time.Time
	err := tx.QueryRow(ctx, heartbeatSQL, node, h.Agent, h.Engines).Scan(&received)
	if errors.Is(err, pgx.ErrNoRows) {
		return pendingHeartbeat(ctx, tx, node, h)
	}
	if err != nil {
		return time.Time{}, err
	}
	return received, recordSlotEvidence(ctx, tx, node, received, h)
}

// pendingHeartbeat takes the budget lock before the node row lock. Slot evidence is recorded before
// the marker is consumed, so the ack confirms the revision the agent actually ran, and an adoption
// rollback to the savepoint keeps the evidence. Only a non-empty capability list consumes the
// marker; a nil or empty list keeps it.
func pendingHeartbeat(ctx context.Context, tx pgx.Tx, node string, h Heartbeat) (time.Time, error) {
	if err := schedules.LockBudgetEvaluation(ctx, tx); err != nil {
		return time.Time{}, err
	}
	var received time.Time
	var pending *string
	err := tx.QueryRow(ctx, pendingHeartbeatSQL, node, h.Agent, h.Engines).Scan(&received, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	if err := recordSlotEvidence(ctx, tx, node, received, h); err != nil {
		return time.Time{}, err
	}
	if pending == nil || len(h.Engines) == 0 {
		return received, nil
	}
	return received, consumePending(ctx, tx, node, *pending, h.Engines)
}

func consumePending(ctx context.Context, tx pgx.Tx, node, engine string, engines []string) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := adoptPending(ctx, sp, node, engine, engines); err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return rbErr
		}
		NoteError(ctx, StageStore, err)
		return nil
	}
	return sp.Commit(ctx)
}

// adoptPending consumes the marker and, when the agent reports that engine, adopts it.
func adoptPending(ctx context.Context, tx pgx.Tx, node, engine string, engines []string) error {
	if _, err := tx.Exec(ctx, consumePendingSQL, node); err != nil {
		return err
	}
	if !slices.Contains(engines, engine) {
		return nil
	}
	_, err := tx.Exec(ctx, adoptDefaultEngineSQL, node, engine)
	return err
}

// adoptDefaultEngineSQL moves a pristine new node from its created Ookla schedule to the
// snapshotted engine. It is a no-op unless the node is still Ookla-only, has no pinned server,
// budget override or stored result, and has an in-sync legacy mirror. A disabled node or schedule
// is still adopted: the node enabled flag is untouched and the cadence, including the schedule
// enabled flag, is copied unchanged under the next revision, so budgets and the mirror tuple are
// preserved and only revisions move. The mirror update leaves the tuple columns
// untouched, so the primary mirror guard does not fire.
const adoptDefaultEngineSQL = `WITH eligible AS (
 SELECT s.node_id,s.interval_minutes,s.offset_minutes,s.enabled,s.revision
 FROM nodes n
 JOIN engine_schedules s ON s.node_id=n.id AND s.engine='ookla'
 JOIN schedules m ON m.node_id=n.id
  AND (m.interval_minutes,m.offset_minutes,m.enabled,m.revision)=(s.interval_minutes,s.offset_minutes,s.enabled,s.revision)
 WHERE n.id=$1 AND n.primary_engine='ookla' AND n.server_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM engine_schedules o WHERE o.node_id=n.id AND o.engine<>'ookla')
  AND NOT EXISTS (SELECT 1 FROM node_engine_servers ns WHERE ns.node_id=n.id AND ns.pinned_server_id IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM usage_budget_overrides u WHERE u.node_id=n.id)
  AND NOT EXISTS (SELECT 1 FROM results r WHERE r.node_id=n.id)
), added AS (
 INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision)
 SELECT node_id,$2,interval_minutes,offset_minutes,enabled,revision+1 FROM eligible
 RETURNING node_id,revision
), removed AS (
 DELETE FROM engine_schedules e USING added WHERE e.node_id=added.node_id AND e.engine='ookla'
), switched AS (
 UPDATE nodes n SET primary_engine=$2,config_revision=config_revision+1,updated_at=now()
 FROM added WHERE n.id=added.node_id
)
UPDATE schedules m SET revision=added.revision,updated_at=now() FROM added WHERE m.node_id=added.node_id`

// recordSlotEvidence runs under the node row lock taken by the heartbeat update
// and writes only rows of that node; old agents send no evidence and change
// nothing. The revision ack confirms the open segment of that exact revision
// once, at the returned last_seen_at and never before the segment began. Skips
// of any revision are stored raw when a segment of that revision overlaps the
// span, so a reader clips them by revision. Future spans and unknown engines or
// revisions are ignored. Validation bounds the skips to slotevidence.MaxSkips.
func recordSlotEvidence(ctx context.Context, tx pgx.Tx, node string, received time.Time, h Heartbeat) error {
	evidence := h.SlotEvidence
	if evidence == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE measurement_slot_segments SET first_confirmed_at=$3
WHERE node_id=$1 AND effective_to IS NULL AND config_revision=$2 AND first_confirmed_at IS NULL AND effective_from<=$3`, node, evidence.Revision, received); err != nil {
		return err
	}
	if len(evidence.Skips) == 0 {
		return nil
	}
	engines := make([]string, 0, len(evidence.Skips))
	revisions := make([]string, 0, len(evidence.Skips))
	froms := make([]int64, 0, len(evidence.Skips))
	throughs := make([]int64, 0, len(evidence.Skips))
	for _, skip := range evidence.Skips {
		engines = append(engines, skip.Engine)
		revisions = append(revisions, skip.Revision)
		froms = append(froms, skip.From)
		throughs = append(throughs, skip.Through)
	}
	_, err := tx.Exec(ctx, `INSERT INTO measurement_slot_skips(node_id,engine,revision,from_minute,through_minute)
SELECT DISTINCT $1::uuid,s.engine,s.revision,s.from_minute,s.through_minute
FROM unnest($2::text[],$3::text[],$4::bigint[],$5::bigint[]) AS s(engine,revision,from_minute,through_minute)
WHERE to_timestamp(s.through_minute*60)<=$6::timestamptz AND EXISTS (
	SELECT 1 FROM measurement_slot_segments g
	WHERE g.node_id=$1::uuid AND g.engine=s.engine AND g.config_revision=s.revision
	AND g.effective_from<to_timestamp((s.through_minute+1)*60)
	AND (g.effective_to IS NULL OR g.effective_to>to_timestamp(s.from_minute*60))
)
ON CONFLICT DO NOTHING`, node, engines, revisions, froms, throughs, received)
	return err
}

func (s *Postgres) publishReleaseEvents(ctx context.Context, tx pgx.Tx, node, agent string) error {
	if s.Events == nil || s.Releases == nil {
		return nil
	}
	// Only a manifest confirmed by the latest refresh may announce a release.
	// For a retained last-good one PublishEventTx is never called, so no dedupe
	// row is written and a publisher failure cannot roll back the heartbeat.
	releaseInfo := s.Releases.CurrentAdvertisement(agent)
	if releaseInfo == nil {
		return nil
	}
	version, _ := releaseInfo["version"].(string)
	link, _ := releaseInfo["url"].(string)
	payload := map[string]string{"version": version, "link": link}
	for _, key := range []string{"agent.update_available", "agent.version_older"} {
		if err := s.Events.PublishEventTx(ctx, tx, key, node, payload); err != nil {
			return err
		}
	}
	return nil
}

const commandColumns = `id::text,node_id::text,type,engine,version,status,created_at,acked_at,phase,pct,result_id::text,error,ack_payload_sha256`

type scanner interface{ Scan(...any) error }

func scanCommand(row scanner) (Command, error) {
	var c Command
	var engine *string
	err := row.Scan(&c.ID, &c.NodeID, &c.Type, &engine, &c.Version, &c.Status, &c.CreatedAt, &c.AckedAt, &c.Phase, &c.Pct, &c.ResultID, &c.Error, &c.AckDigest)
	if engine != nil {
		c.Engine = *engine
	}
	c.CreatedAt = c.CreatedAt.UTC()
	if c.AckedAt != nil {
		utc := c.AckedAt.UTC()
		c.AckedAt = &utc
	}
	return c, err
}
func (s *Postgres) Commands(ctx context.Context, node string) ([]Command, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+commandColumns+` FROM agent_commands WHERE node_id=$1 AND status IN ('pending','running') ORDER BY created_at,id LIMIT 100`, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commands := []Command{}
	for rows.Next() {
		c, scanErr := scanCommand(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		commands = append(commands, c)
	}
	return commands, rows.Err()
}
func (s *Postgres) Ack(ctx context.Context, node, id string, a Ack) (Command, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Command{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	current, err := scanCommand(tx.QueryRow(ctx, `SELECT `+commandColumns+` FROM agent_commands WHERE id=$1 AND node_id=$2 FOR UPDATE`, id, node))
	if errors.Is(err, pgx.ErrNoRows) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	if current.Type == "list_servers" {
		if a.Status == "succeeded" && a.Servers == nil || a.Status != "succeeded" && a.Servers != nil {
			return Command{}, ErrInvalid
		}
	} else if a.Servers != nil {
		return Command{}, ErrInvalid
	}
	next, err := ApplyAck(current, a)
	if err != nil {
		return Command{}, err
	}
	if sameAck(current, next) {
		return current, nil
	}
	next, err = scanCommand(tx.QueryRow(ctx, `UPDATE agent_commands SET status=$3,phase=$4,pct=$5,result_id=$6,error=$7,ack_payload_sha256=$8,acked_at=CASE WHEN $3 IN ('succeeded','failed') THEN clock_timestamp() ELSE NULL END WHERE id=$1 AND node_id=$2 RETURNING `+commandColumns, id, node, next.Status, next.Phase, next.Pct, next.ResultID, next.Error, next.AckDigest))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return Command{}, ErrInvalid
		}
		return Command{}, err
	}
	if current.Type == "list_servers" && next.Status == "succeeded" {
		if _, err = tx.Exec(ctx, `INSERT INTO node_engine_servers(node_id,engine,servers,refreshed_at)
VALUES($1,$2,$3::jsonb,clock_timestamp()) ON CONFLICT(node_id,engine) DO UPDATE
SET servers=EXCLUDED.servers,refreshed_at=EXCLUDED.refreshed_at`, node, current.Engine, jsonValue(*a.Servers)); err != nil {
			return Command{}, err
		}
	}
	if s.Events != nil && next.Type == "update_agent" && (next.Status == "succeeded" || next.Status == "failed") {
		key, reason := "agent.update_applied", ""
		if next.Status == "failed" {
			key, reason = "agent.update_failed", "Agent update command reported failure."
		}
		version := ""
		if next.Version != nil {
			version = *next.Version
		}
		if err := s.Events.PublishEventTx(ctx, tx, key, node, map[string]string{"version": version, "failure_reason": reason}); err != nil {
			return Command{}, err
		}
	}
	return next, tx.Commit(ctx)
}

func resultEngine(name string) string {
	if name == "" {
		return "ookla"
	}
	return name
}
