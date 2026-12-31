package alerts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jooservices/speedtest/internal/center/jobs"
)

// DB is the subset of pgxpool.Pool used by the alert engine and API.
type DB interface {
	Begin(context.Context) (pgx.Tx, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ChannelReadiness filters alert channels to those currently configured for delivery.
type ChannelReadiness interface {
	ConfiguredChannels(context.Context, pgx.Tx, []string) ([]string, error)
}

// Store owns alert rule/event reads and writes and the incremental evaluator.
type Store struct {
	// ObserveRun reports pass success without changing worker behavior.
	ObserveRun       func(bool)
	DB               DB
	AppKey           []byte
	ChannelReadiness ChannelReadiness
	Now              func() time.Time
	Random           io.Reader
	Logger           *slog.Logger
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) random() io.Reader {
	if s.Random != nil {
		return s.Random
	}
	return rand.Reader
}

const ruleColumns = `id::text,name,metric,op,value,for_tests,node_ids IS NULL,
	COALESCE(node_ids::text[],ARRAY[]::text[]),severity,channels,enabled,revision,COALESCE(engine,'')`

type rowScanner interface{ Scan(...any) error }

func scanRule(row rowScanner) (Rule, error) {
	var r Rule
	var all bool
	err := row.Scan(&r.ID, &r.Name, &r.Metric, &r.Op, &r.Value, &r.ForTests, &all, &r.NodeIDs, &r.Severity, &r.Channels, &r.Enabled, &r.Revision, &r.Engine)
	if err != nil {
		return Rule{}, err
	}
	r.AllNodes = all
	r = ruleView(r)
	return r, nil
}

// eventBaseColumns are the stored event fields in scanEvent order; the schedule projection follows them.
var eventBaseColumns = []string{"id::text", "rule_id::text", "node_id::text", "isp_id::text", "severity", "ts", "resolved_at", "title", "detail", "acked"}

// eventColumns reads an unaliased alert_events row. It is built from the same list as qualifyEventColumns so GET,
// acknowledgement and list reads all scan identical columns.
var eventColumns = eventColumnList("")

func qualifyEventColumns(alias string) string {
	return eventColumnList(alias + ".")
}

// eventColumnList prefixes every column with a code-defined alias (never request input).
func eventColumnList(prefix string) string {
	cols := make([]string, 0, len(eventBaseColumns)+1)
	for _, column := range eventBaseColumns {
		cols = append(cols, prefix+column)
	}
	return strings.Join(append(cols, scheduleColumn(prefix)), ",")
}

// scheduleColumn reads only the schedule keys of test.overdue and test.on_schedule payloads in the same row query;
// every other event yields NULL, so no other payload content reaches the client.
func scheduleColumn(p string) string {
	return `CASE WHEN ` + p + `event_key IN ('test.overdue','test.on_schedule') THEN jsonb_build_object('event',` + p +
		`event_key,'engine',` + p + `payload->>'engine','dueAt',` + p + `payload->>'due_at_utc','kind',` + p + `payload->>'kind') END`
}

func scanEvent(row rowScanner) (Event, error) {
	var e Event
	var ruleID *string
	var nodeID *string
	var ispID *string
	var ts time.Time
	var resolved *time.Time
	var schedule []byte
	if err := row.Scan(&e.ID, &ruleID, &nodeID, &ispID, &e.Severity, &ts, &resolved, &e.Title, &e.Detail, &e.Acked, &schedule); err != nil {
		return Event{}, err
	}
	e.RuleID = ruleID
	e.NodeID = nodeID
	e.ISPID = ispID
	e.Schedule = scheduleProjection(schedule)
	e.TS = ts.UTC().Format(time.RFC3339Nano)
	if resolved != nil {
		value := resolved.UTC().Format(time.RFC3339Nano)
		e.ResolvedAt = &value
	}
	return e, nil
}

func ruleETag(id string, revision int64) string {
	return fmt.Sprintf(`"alert-rule-%s-%d"`, id, revision)
}

func eventETag(e Event) string {
	state := e.ID + "\x00" + e.TS + "\x00" + fmt.Sprint(e.Acked)
	if e.ResolvedAt != nil {
		state += "\x00" + *e.ResolvedAt
	}
	hash := sha256.Sum256([]byte(state))
	return `"alert-event-` + e.ID + `-` + hex.EncodeToString(hash[:6]) + `"`
}

// ListRules returns a stable page of rules and the total number of rules.
func (s *Store) ListRules(ctx context.Context, page, size int) ([]Rule, int, error) {
	var total int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM alert_rules`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+ruleColumns+` FROM alert_rules ORDER BY created_at,id LIMIT $1 OFFSET $2`, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	rules := make([]Rule, 0)
	for rows.Next() {
		r, scanErr := scanRule(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		rules = append(rules, r)
	}
	return rules, total, rows.Err()
}

// GetRule reads one rule and its strong revision ETag.
func (s *Store) GetRule(ctx context.Context, id string) (Rule, string, error) {
	if !validUUID(id) {
		return Rule{}, "", ErrNotFound
	}
	r, err := scanRule(s.DB.QueryRow(ctx, `SELECT `+ruleColumns+` FROM alert_rules WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Rule{}, "", ErrNotFound
	}
	if err != nil {
		return Rule{}, "", err
	}
	return r, ruleETag(r.ID, r.Revision), nil
}

// ReplaceRule atomically replaces a rule only if its ETag still matches.
// With in.KeepEngine and an empty in.Engine it keeps the stored engine pin.
func (s *Store) ReplaceRule(ctx context.Context, id string, in RuleInput, ifMatch string) (Rule, string, error) {
	if !validUUID(id) {
		return Rule{}, "", ErrNotFound
	}
	clean, err := NormalizeRule(in)
	if err != nil {
		return Rule{}, "", err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Rule{}, "", err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err = lockRuleForChange(ctx, tx, id, ifMatch); err != nil {
		return Rule{}, "", err
	}
	if err = checkNodeIDs(ctx, tx, clean); err != nil {
		return Rule{}, "", err
	}
	if err = closeRuleStreaks(ctx, tx, id, s.now()); err != nil {
		return Rule{}, "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE alert_rules SET name=$2,metric=$3,op=$4,value=$5,for_tests=$6,node_ids=$7,
		severity=$8,channels=$9,enabled=$10,engine=CASE WHEN $12::boolean AND $11::text='' THEN engine ELSE NULLIF($11::text,'') END,
		revision=revision+1,updated_at=now() WHERE id=$1`,
		id, clean.Name, clean.Metric, clean.Op, clean.Value, clean.ForTests, ruleNodeIDs(clean), clean.Severity, clean.Channels, clean.Enabled, clean.Engine, clean.KeepEngine); err != nil {
		return Rule{}, "", err
	}
	r, err := scanRule(tx.QueryRow(ctx, `SELECT `+ruleColumns+` FROM alert_rules WHERE id=$1`, id))
	if err != nil {
		return Rule{}, "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return Rule{}, "", err
	}
	return r, ruleETag(r.ID, r.Revision), nil
}

// DeleteRule deletes the rule while keeping its historical events detached.
func (s *Store) DeleteRule(ctx context.Context, id, ifMatch string) error {
	if !validUUID(id) {
		return ErrNotFound
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err = lockRuleForChange(ctx, tx, id, ifMatch); err != nil {
		return err
	}
	if err = closeRuleStreaks(ctx, tx, id, s.now()); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM alert_rules WHERE id=$1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockRuleForChange takes the rule-set advisory lock exclusively, then FOR UPDATE on the rule, and checks its ETag.
// The advisory lock comes first, so a change never waits for it while holding a rule row that an evaluation holding
// the shared lock needs. It also makes evaluations whose snapshot would not match the rule wait (see ruleSetLockKey).
func lockRuleForChange(ctx context.Context, tx pgx.Tx, id, ifMatch string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, ruleSetLockKey); err != nil {
		return err
	}
	var revision int64
	err := tx.QueryRow(ctx, `SELECT revision FROM alert_rules WHERE id=$1 FOR UPDATE`, id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if ruleETag(id, revision) != ifMatch {
		return ErrStale
	}
	return nil
}

func closeRuleStreaks(ctx context.Context, tx pgx.Tx, ruleID string, at time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE alert_events e SET resolved_at=GREATEST(e.ts,$2)
		FROM alert_state s WHERE s.rule_id=$1 AND s.active AND s.active_event_id=e.id AND e.resolved_at IS NULL`, ruleID, at); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM alert_state WHERE rule_id=$1`, ruleID)
	return err
}

func checkNodeIDs(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, in RuleInput) error {
	if in.AllNodes {
		return nil
	}
	var count int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM nodes WHERE id=ANY($1::uuid[])`, in.NodeIDs).Scan(&count); err != nil {
		return err
	}
	if count != len(in.NodeIDs) {
		return ErrInvalid
	}
	return nil
}

func ruleNodeIDs(in RuleInput) []string {
	if in.AllNodes {
		return nil
	}
	return in.NodeIDs
}

// querier is the read side shared by DB and a transaction, so Activity and Summary scan the same rows.
type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// ListEvents returns a newest-first page matching the event activity filters. With a cursor the page starts right
// after it and the total counts the earlier pages as full, so a traversal stays consistent with what it has shown.
func (s *Store) ListEvents(ctx context.Context, filter EventFilter, page, size int) ([]Event, int, error) {
	return listEvents(ctx, s.DB, filter, page, size)
}

func listEvents(ctx context.Context, q querier, filter EventFilter, page, size int) ([]Event, int, error) {
	where, args := eventWhere(filter)
	where, args, skipped := eventCursor(filter, where, args, (page-1)*size)
	var total int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM alert_events e WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.Query(ctx, `SELECT `+qualifyEventColumns("e")+` FROM alert_events e WHERE `+where+` ORDER BY e.ts DESC,e.id DESC LIMIT $10 OFFSET $11`, append(args, size, (page-1)*size-skipped)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	events := make([]Event, 0)
	for rows.Next() {
		e, scanErr := scanEvent(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		events = append(events, e)
	}
	return events, skipped + total, rows.Err()
}

// eventCursor adds the keyset predicate ($8, $9) to the shared filter. With a cursor it returns the rows already paged
// (before), which replace the offset; without one it matches every row and returns 0.
func eventCursor(filter EventFilter, where string, args []any, before int) (string, []any, int) {
	var ts, id any
	if filter.CursorTS.IsZero() {
		before = 0
	} else {
		ts, id = filter.CursorTS.UTC(), filter.CursorID
	}
	return where + ` AND ($8::timestamptz IS NULL OR (e.ts,e.id)<($8::timestamptz,$9::uuid))`, append(args, ts, id), before
}

// GetEvent reads a single event and its acknowledgement ETag.
func (s *Store) GetEvent(ctx context.Context, id string) (Event, string, error) {
	if !validUUID(id) {
		return Event{}, "", ErrNotFound
	}
	e, err := scanEvent(s.DB.QueryRow(ctx, `SELECT `+eventColumns+` FROM alert_events WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, "", ErrNotFound
	}
	if err != nil {
		return Event{}, "", err
	}
	return e, eventETag(e), nil
}

// Acknowledge sets or clears the attention flag without changing the alert streak.
func (s *Store) Acknowledge(ctx context.Context, id string, acked bool, ifMatch string) (Event, string, error) {
	if !validUUID(id) {
		return Event{}, "", ErrNotFound
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Event{}, "", err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	e, err := scanEvent(tx.QueryRow(ctx, `SELECT `+eventColumns+` FROM alert_events WHERE id=$1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, "", ErrNotFound
	}
	if err != nil {
		return Event{}, "", err
	}
	if eventETag(e) != ifMatch {
		return Event{}, "", ErrStale
	}
	if _, err = tx.Exec(ctx, `UPDATE alert_events SET acked=$2 WHERE id=$1`, id, acked); err != nil {
		return Event{}, "", err
	}
	e.Acked = acked
	if err = tx.Commit(ctx); err != nil {
		return Event{}, "", err
	}
	return e, eventETag(e), nil
}

func validUUID(id string) bool { return uuidPattern.MatchString(strings.ToLower(id)) }

// AcknowledgeAll acknowledges every event that is unacknowledged now and records the work as a job. Events that
// arrive afterwards are not touched. The update is one statement, so the job is already finished when it is returned.
func (s *Store) AcknowledgeAll(ctx context.Context) (string, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	id, err := jobs.Start(ctx, tx, "alerts-acknowledge-all")
	if err != nil {
		return "", err
	}
	_, execErr := tx.Exec(ctx, `UPDATE alert_events SET acked = true WHERE acked = false AND ts <= $1`, s.now())
	if err := jobs.Finish(ctx, tx, id, execErr); err != nil {
		return "", err
	}
	if execErr != nil {
		return "", execErr
	}
	return id, tx.Commit(ctx)
}

// eventWhere builds the shared activity filter over alias e with placeholders $1-$7. It has no lower ts bound, so
// ongoing events stay visible however old they are, and Ongoing and Unacked are independent of each other.
func eventWhere(filter EventFilter) (string, []any) {
	var node, isp, asOf any
	if filter.NodeID != "" {
		node = filter.NodeID
	}
	if filter.ISPID != "" {
		isp = filter.ISPID
	}
	if !filter.AsOf.IsZero() {
		asOf = filter.AsOf.UTC()
	}
	args := []any{filter.State == "open", filter.Severity, node, isp, filter.Ongoing, filter.Unacked, asOf}
	where := `($1::boolean=false OR e.acked=false) AND ($2::text='' OR e.severity=$2) AND ($3::uuid IS NULL OR e.node_id=$3)
		AND ($4::uuid IS NULL OR e.isp_id=$4::uuid) AND ($5::text='' OR (e.resolved_at IS NULL)=($5::text='true'))
		AND ($6::text='' OR e.acked=($6::text='false')) AND ($7::timestamptz IS NULL OR e.ts<=$7::timestamptz)`
	return where, args
}

// PreviewAcknowledge returns the unacknowledged events matching filter, newest first and bounded by MaxAckIDs.
// An unset AsOf is pinned to now, or to the newest matching event's ts when that is later (an event stamped ahead of the
// center clock is listed by Activity, which has no ts bound), and returned so a confirmation can repeat exactly this
// scope. Total, the newest ts and the IDs come from one statement, so they always describe the same snapshot. It never
// writes.
func (s *Store) PreviewAcknowledge(ctx context.Context, filter EventFilter) (AckPreview, error) {
	filter.Unacked = "true"
	preview := AckPreview{IDs: make([]string, 0)}
	supplied := !filter.AsOf.IsZero()
	// Unsupplied scopes run without a ts bound: the pinned instant is never before max(ts), so the unbounded rows are
	// exactly the pinned rows. The window aggregates are computed before LIMIT, so Total counts every match while at most
	// MaxAckIDs IDs are returned; zero matches return no row and leave Total 0 and latest nil.
	where, args := eventWhere(filter)
	rows, err := s.DB.Query(ctx, `SELECT e.id::text,count(*) OVER(),max(e.ts) OVER() FROM alert_events e WHERE `+where+
		` ORDER BY e.ts DESC,e.id DESC LIMIT $8`, append(args, MaxAckIDs)...)
	if err != nil {
		return AckPreview{}, err
	}
	defer rows.Close()
	var latest *time.Time
	for rows.Next() {
		var id string
		// Every row repeats the same count and max, so rescanning them per row is harmless.
		if err = rows.Scan(&id, &preview.Total, &latest); err != nil {
			return AckPreview{}, err
		}
		preview.IDs = append(preview.IDs, id)
	}
	if err = rows.Err(); err != nil {
		return AckPreview{}, err
	}
	rows.Close()
	if !supplied {
		filter.AsOf = previewInstant(s.now(), latest)
	}
	preview.AsOf = filter.AsOf.UTC().Format(time.RFC3339Nano)
	preview.Truncated = preview.Total > len(preview.IDs)
	return preview, nil
}

// previewInstant is the asOf a preview pins: the center clock, or the newest matching event's ts when that is later,
// so clock skew between the ts source and this process cannot hide a listed event from the bulk scope.
func previewInstant(now time.Time, latest *time.Time) time.Time {
	if latest != nil && latest.After(now) {
		return latest.UTC()
	}
	return now.UTC()
}

func normalizeEventIDs(ids []string) ([]string, error) {
	if len(ids) < 1 || len(ids) > MaxAckIDs {
		return nil, ErrInvalid
	}
	clean := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if !uuidPattern.MatchString(id) || seen[id] {
			return nil, ErrInvalid
		}
		seen[id] = true
		clean = append(clean, id)
	}
	return clean, nil
}
