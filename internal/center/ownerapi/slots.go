package ownerapi

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/jooservices/speedtest/internal/center/catalog"
	"github.com/jooservices/speedtest/internal/center/measurements"
	"github.com/jooservices/speedtest/internal/center/schedules"
)

const (
	slotTimeout         = 30 * time.Second
	slotRollbackTimeout = 5 * time.Second
	maxSlotRows         = int(measurements.MaxWindow / time.Minute)
	overdueEvent        = "test.overdue"
)

// SlotCategories names the six reconciliation categories in export order, derived from slotStates.
var SlotCategories = func() (names [6]string) {
	for i, st := range slotStates {
		names[i] = string(st)
	}
	return names
}()

// slotEpoch is the earliest accepted window start; earlier instants precede the first slot minute.
var slotEpoch = time.Date(1970, time.January, 1, 0, 1, 0, 0, time.UTC)

// slotStates holds the walk states in the order of SlotCategories.
var slotStates = [6]schedules.SlotState{
	schedules.ReceivedSuccess,
	schedules.ReceivedFailure,
	schedules.ExplainedExclusion,
	schedules.PendingGrace,
	schedules.Missing,
	schedules.InsufficientHistory,
}

var slotEngines = map[string]bool{"ookla": true, "librespeed": true}

// slotRevision accepts only revisions that are safe, non-formula CSV cells.
var slotRevision = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._:-]{0,127}$`)

var errSlotShape = errors.New("ownerapi: slot reconciliation is inconsistent")

var errSlotGrace = errors.New("ownerapi: configured overdue grace is not an integer in range")

const slotNodeSQL = `SELECT id::text FROM nodes WHERE id = $1::uuid`

// overdueGraceSQL reads the JSON type and, for a number, the numeric value of the configured
// test.overdue grace threshold. A missing setting yields no row; a missing key yields a NULL type.
const overdueGraceSQL = `SELECT jsonb_typeof(thresholds -> $2::text),
	CASE WHEN jsonb_typeof(thresholds -> $2::text) = 'number' THEN (thresholds ->> $2::text)::numeric END
FROM notification_event_settings WHERE event_key = $1::text`

// SlotQuery selects one node and engine over the half-open UTC window [From, To).
type SlotQuery struct {
	Node, Engine string
	From, To     time.Time
}

// SlotRow is one expected scheduled slot; it carries no result identifiers.
type SlotRow struct {
	Due      time.Time
	Revision string
	Category string
}

// SlotReport is a complete reconciliation; Totals follows the order of SlotCategories.
type SlotReport struct {
	Node, Engine    string
	From, To        time.Time
	GraceMinutes    int
	HistoryComplete bool
	Expected        int
	Totals          [6]int
	Rows            []SlotRow
}

// SlotReconciliation reconciles every expected slot of one node and engine in a single
// repeatable-read, read-only transaction. It returns ErrInvalid for a bad query, ErrNotFound for
// an unknown node and never a partial report.
func (s *Store) SlotReconciliation(ctx context.Context, q SlotQuery) (SlotReport, error) {
	// PostgreSQL keeps microseconds; use the same precision for validation and the walk.
	now := s.now().Truncate(time.Microsecond)
	q, err := checkSlotQuery(q, now)
	if err != nil {
		return SlotReport{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, slotTimeout)
	defer cancel()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return SlotReport{}, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), slotRollbackTimeout)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return SlotReport{}, err
	}
	rep, err := readSlots(ctx, tx, q, now)
	if err != nil {
		return SlotReport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SlotReport{}, err
	}
	return rep, nil
}

// checkSlotQuery requires a UUID node, a canonical engine and a positive UTC window with at most
// microsecond precision, no longer than measurements.MaxWindow, starting no earlier than slotEpoch
// and not ending after now. Each rejection wraps ErrInvalid with its reason.
func checkSlotQuery(q SlotQuery, now time.Time) (SlotQuery, error) {
	q.From, q.To = q.From.UTC(), q.To.UTC()
	reason := ""
	switch {
	case !validUUID(q.Node):
		reason = "node must be a UUID"
	case !slotEngines[q.Engine]:
		reason = "unknown engine"
	case !q.From.Equal(q.From.Truncate(time.Microsecond)) || !q.To.Equal(q.To.Truncate(time.Microsecond)):
		reason = "window bounds must have at most microsecond precision"
	case q.From.Before(slotEpoch):
		reason = "window starts before 1970-01-01T00:01:00Z"
	case !q.From.Before(q.To):
		reason = "window must end after it starts"
	case q.To.Sub(q.From) > measurements.MaxWindow:
		reason = "window exceeds the maximum length"
	case q.To.After(now):
		reason = "window ends in the future"
	}
	if reason != "" {
		return SlotQuery{}, fmt.Errorf("%w: %s", ErrInvalid, reason)
	}
	return q, nil
}

func readSlots(ctx context.Context, tx pgx.Tx, q SlotQuery, now time.Time) (SlotReport, error) {
	node, err := slotNodeID(ctx, tx, q.Node)
	if err != nil {
		return SlotReport{}, err
	}
	grace, err := overdueGraceMinutes(ctx, tx)
	if err != nil {
		return SlotReport{}, err
	}
	rep := SlotReport{Node: node, Engine: q.Engine, From: q.From, To: q.To, GraceMinutes: grace}
	cov, err := measurements.Walk(ctx, tx, node, q.Engine, q.From, q.To, now, time.Duration(grace)*time.Minute, rep.add)
	if err != nil {
		return SlotReport{}, err
	}
	if err := rep.finish(cov); err != nil {
		return SlotReport{}, err
	}
	return rep, nil
}

func slotNodeID(ctx context.Context, tx pgx.Tx, id string) (string, error) {
	var node string
	err := tx.QueryRow(ctx, slotNodeSQL, id).Scan(&node)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return node, err
}

// overdueGraceMinutes returns the configured test.overdue grace, or the catalog default when no
// setting or key exists. A configured value that is not a JSON number with an integral value in
// range (10 and 10.0 alike; never a string) fails the export.
func overdueGraceMinutes(ctx context.Context, tx pgx.Tx) (int, error) {
	var typ *string
	var num pgtype.Numeric
	err := tx.QueryRow(ctx, overdueGraceSQL, overdueEvent, catalog.OverdueGraceKey).Scan(&typ, &num)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && typ == nil) {
		return catalog.OverdueGraceDefault, nil
	}
	if err != nil {
		return 0, err
	}
	if *typ != "number" || !num.Valid {
		return 0, errSlotGrace
	}
	return graceFromNumeric(num)
}

// graceFromNumeric converts a valid numeric grace to minutes, requiring an integral value in range.
func graceFromNumeric(num pgtype.Numeric) (int, error) {
	n, err := num.Int64Value()
	if err != nil || !n.Valid || n.Int64 < catalog.OverdueGraceMin || n.Int64 > catalog.OverdueGraceMax {
		return 0, errSlotGrace
	}
	return int(n.Int64), nil
}

func (r *SlotReport) add(e measurements.Entry) error {
	if len(r.Rows) >= maxSlotRows {
		return errSlotShape
	}
	i := slotStateIndex(e.State)
	if i < 0 || e.Due.IsZero() || !slotRevision.MatchString(e.Revision) {
		return errSlotShape
	}
	r.Rows = append(r.Rows, SlotRow{Due: e.Due.UTC(), Revision: e.Revision, Category: SlotCategories[i]})
	return nil
}

// finish copies the coverage and checks that every expected slot was yielded exactly once.
func (r *SlotReport) finish(cov measurements.Coverage) error {
	total := 0
	for i, st := range slotStates {
		n, ok := cov.Counts[st]
		if !ok || n < 0 {
			return errSlotShape
		}
		r.Totals[i] = n
		total += n
	}
	if total != cov.Expected || len(r.Rows) != cov.Expected {
		return errSlotShape
	}
	r.Expected = cov.Expected
	r.HistoryComplete = cov.HistoryComplete
	return nil
}

func slotStateIndex(st schedules.SlotState) int {
	for i, s := range slotStates {
		if s == st {
			return i
		}
	}
	return -1
}
