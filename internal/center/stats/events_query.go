package stats

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// eventsDisableJIT turns JIT compilation off for the surrounding transaction
// only. Once the tables are analysed, the planner estimates the events query far
// above jit_above_cost; on the measured development session with jit=on it spent
// about 1.5s compiling a plan that returns at most 501 rows in under 200ms. The
// setting reverts when the transaction ends.
const eventsDisableJIT = `SET LOCAL jit = off`

// eventsRollbackTimeout bounds the rollback that always ends the events
// transaction. The rollback is detached from caller cancellation, so the pooled
// session is reset instead of being discarded mid-transaction.
const eventsRollbackTimeout = 5 * time.Second

var errEventsNoDB = errors.New("statistics events: database is not configured")

// eventsBeginner is implemented by *pgxpool.Pool and pgx.Tx. On a pgx.Tx, Begin
// creates a savepoint, and rolling that back also undoes SET LOCAL.
type eventsBeginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

type eventsQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func eventsArgs(q Query) []any {
	return []any{q.nodeIDs(), q.From, q.To, q.Engine, q.ISP}
}

// runEventsQuery runs eventsSQL without JIT when db can open a transaction. It
// falls back to the plain query for databases that cannot.
func runEventsQuery(ctx context.Context, db DB, args []any) (EventsResponse, error) {
	if db == nil {
		return EventsResponse{}, errEventsNoDB
	}
	if beginner, ok := db.(eventsBeginner); ok {
		return runEventsWithoutJIT(ctx, beginner, args)
	}
	return queryEventsOn(ctx, db, args)
}

// runEventsWithoutJIT reads the events in a transaction that is always rolled
// back. The query is read-only, and a rollback (unlike a commit or a savepoint
// release) also undoes SET LOCAL when db is an outer transaction. The rollback
// is deferred, so it also runs if the read panics. Any error yields a zero response.
func runEventsWithoutJIT(ctx context.Context, db eventsBeginner, args []any) (result EventsResponse, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return EventsResponse{}, fmt.Errorf("begin statistics events transaction: %w", err)
	}
	defer func() {
		if err = errors.Join(err, endEventsTx(ctx, tx)); err != nil {
			result = EventsResponse{}
		}
	}()
	return readEventsWithoutJIT(ctx, tx, args)
}

func readEventsWithoutJIT(ctx context.Context, tx pgx.Tx, args []any) (EventsResponse, error) {
	if _, err := tx.Exec(ctx, eventsDisableJIT); err != nil {
		return EventsResponse{}, fmt.Errorf("disable statistics events jit: %w", err)
	}
	return queryEventsOn(ctx, tx, args)
}

// eventsExecMode is passed as the first query argument, so pgx sends the events
// statement as PostgreSQL's unnamed statement on every call. The default cached
// mode reuses a named prepared statement. The server may switch that statement
// to a generic plan that ignores the actual filter values. The mode applies to
// this call only. Connection and session settings are not changed.
const eventsExecMode = pgx.QueryExecModeDescribeExec

// queryEventsOn closes the rows before returning, so a transaction can end
// right after it.
func queryEventsOn(ctx context.Context, db eventsQuerier, args []any) (EventsResponse, error) {
	rows, err := db.Query(ctx, eventsSQL, append([]any{eventsExecMode}, args...)...)
	if err != nil {
		return EventsResponse{}, fmt.Errorf("query statistics events: %w", err)
	}
	defer rows.Close()
	return collectEvents(rows)
}

func endEventsTx(ctx context.Context, tx pgx.Tx) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventsRollbackTimeout)
	defer cancel()
	if err := tx.Rollback(rollbackCtx); err != nil {
		return fmt.Errorf("end statistics events transaction: %w", err)
	}
	return nil
}
