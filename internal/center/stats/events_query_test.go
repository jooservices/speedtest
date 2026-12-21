package stats

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The production pool and outer transactions must both take the JIT-free path.
var (
	_ eventsBeginner = (*pgxpool.Pool)(nil)
	_ eventsBeginner = pgx.Tx(nil)
)

type jitCallLog struct{ calls []string }

func (l *jitCallLog) add(call string) { l.calls = append(l.calls, call) }

type jitFakeRows struct {
	pgx.Rows
	source *eventTestRows
	log    *jitCallLog
}

func (r *jitFakeRows) Next() bool             { return r.source.Next() }
func (r *jitFakeRows) Scan(dest ...any) error { return r.source.Scan(dest...) }
func (r *jitFakeRows) Err() error             { return r.source.Err() }
func (r *jitFakeRows) Close()                 { r.log.add("close") }

type jitFakeTx struct {
	pgx.Tx
	log              *jitCallLog
	rows             *eventTestRows
	execErr          error
	queryErr         error
	queryPanic       bool
	rollbackErr      error
	sql              string
	args             []any
	rollbackCtxErr   error
	rollbackDeadline bool
}

func newJITFakeTx(count int) *jitFakeTx {
	rows := &eventTestRows{items: make([]Event, count)}
	for i := range rows.items {
		rows.items[i] = Event{ID: strconv.Itoa(i), Type: "ip_change", Label: "IP a → b", TS: time.Unix(int64(count-i), 0)}
	}
	return &jitFakeTx{log: &jitCallLog{}, rows: rows}
}

func (tx *jitFakeTx) Exec(ctx context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.log.add(sql)
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	return pgconn.CommandTag{}, tx.execErr
}

func (tx *jitFakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.log.add("query")
	tx.sql, tx.args = sql, args
	if tx.queryPanic {
		panic("events query panicked")
	}
	if tx.queryErr != nil {
		return nil, tx.queryErr
	}
	return &jitFakeRows{source: tx.rows, log: tx.log}, nil
}

func (tx *jitFakeTx) Rollback(ctx context.Context) error {
	tx.log.add("rollback")
	_, tx.rollbackDeadline = ctx.Deadline()
	tx.rollbackCtxErr = ctx.Err()
	return tx.rollbackErr
}

type jitFakeDB struct {
	DB
	tx       *jitFakeTx
	beginErr error
}

func (db *jitFakeDB) Begin(context.Context) (pgx.Tx, error) {
	if db.beginErr != nil {
		return nil, db.beginErr
	}
	return db.tx, nil
}

type jitDirectDB struct {
	DB
	log  *jitCallLog
	rows *eventTestRows
}

func (db *jitDirectDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	db.log.add("query")
	return &jitFakeRows{source: db.rows, log: db.log}, nil
}

func assertTruncatedEventsWithUTCLead(t *testing.T, got EventsResponse, err error) {
	t.Helper()
	if err != nil || len(got.Items) != MaxEvents || !got.Truncated || got.Items[0].ID != "0" || got.Items[0].TS.Location() != time.UTC {
		t.Fatalf("events = count:%d truncated:%t err:%v", len(got.Items), got.Truncated, err)
	}
}

func TestStoreEventsDisablesJITInsideItsOwnRolledBackTransaction(t *testing.T) {
	db := &jitFakeDB{tx: newJITFakeTx(MaxEvents + 1)}
	q := Query{NodeIDs: []string{"node-a"}, NodesSet: true, Engine: "ookla", ISP: "Carrier A", From: time.Unix(10, 0), To: time.Unix(20, 0)}
	got, err := (&Store{DB: db}).Events(t.Context(), q)
	assertTruncatedEventsWithUTCLead(t, got, err)
	if want := []string{eventsDisableJIT, "query", "close", "rollback"}; !reflect.DeepEqual(db.tx.log.calls, want) {
		t.Fatalf("transaction calls = %v, want %v", db.tx.log.calls, want)
	}
	if db.tx.sql != eventsSQL || !reflect.DeepEqual(db.tx.args, []any{pgx.QueryExecModeDescribeExec, q.nodeIDs(), q.From, q.To, q.Engine, q.ISP}) {
		t.Fatalf("events query args = %v", db.tx.args)
	}
	if db.tx.rollbackCtxErr != nil || !db.tx.rollbackDeadline {
		t.Fatalf("rollback context err=%v deadline=%t", db.tx.rollbackCtxErr, db.tx.rollbackDeadline)
	}
}

func TestStoreEventsTransactionFailuresReturnZeroResponse(t *testing.T) {
	errFail, errRollback := errors.New("database failed"), errors.New("rollback failed")
	tests := []struct {
		name     string
		mutate   func(*jitFakeDB)
		wantErrs []error
		wantLog  []string
	}{
		{"begin", func(db *jitFakeDB) { db.beginErr = errFail }, []error{errFail}, nil},
		{"disable jit", func(db *jitFakeDB) { db.tx.execErr = errFail }, []error{errFail}, []string{eventsDisableJIT, "rollback"}},
		{"query", func(db *jitFakeDB) { db.tx.queryErr = errFail }, []error{errFail}, []string{eventsDisableJIT, "query", "rollback"}},
		{"rows", func(db *jitFakeDB) { db.tx.rows.err = errFail }, []error{errFail}, []string{eventsDisableJIT, "query", "close", "rollback"}},
		{"rollback", func(db *jitFakeDB) { db.tx.rollbackErr = errRollback }, []error{errRollback}, []string{eventsDisableJIT, "query", "close", "rollback"}},
		{"query and rollback", func(db *jitFakeDB) { db.tx.queryErr, db.tx.rollbackErr = errFail, errRollback }, []error{errFail, errRollback}, []string{eventsDisableJIT, "query", "rollback"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := &jitFakeDB{tx: newJITFakeTx(2)}
			tc.mutate(db)
			got, err := (&Store{DB: db}).Events(t.Context(), Query{})
			if err == nil || !reflect.DeepEqual(got, EventsResponse{}) {
				t.Fatalf("events = %+v err=%v, want zero response and error", got, err)
			}
			for _, want := range tc.wantErrs {
				if !errors.Is(err, want) {
					t.Fatalf("events err = %v, want %v", err, want)
				}
			}
			if !reflect.DeepEqual(db.tx.log.calls, tc.wantLog) {
				t.Fatalf("transaction calls = %v, want %v", db.tx.log.calls, tc.wantLog)
			}
		})
	}
}

func TestStoreEventsRollsBackWithLiveContextAfterCancellation(t *testing.T) {
	db := &jitFakeDB{tx: newJITFakeTx(1)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := (&Store{DB: db}).Events(ctx, Query{})
	if !errors.Is(err, context.Canceled) || got.Items != nil {
		t.Fatalf("cancelled events = %+v err=%v", got, err)
	}
	if want := []string{eventsDisableJIT, "rollback"}; !reflect.DeepEqual(db.tx.log.calls, want) {
		t.Fatalf("transaction calls = %v, want %v", db.tx.log.calls, want)
	}
	if db.tx.rollbackCtxErr != nil || !db.tx.rollbackDeadline {
		t.Fatalf("rollback inherited cancellation: err=%v deadline=%t", db.tx.rollbackCtxErr, db.tx.rollbackDeadline)
	}
}

func TestStoreEventsAC3RollsBackWhenReadPanics(t *testing.T) {
	db := &jitFakeDB{tx: newJITFakeTx(1)}
	db.tx.queryPanic = true
	defer func() {
		if recover() == nil {
			t.Fatal("events swallowed the query panic")
		}
		if want := []string{eventsDisableJIT, "query", "rollback"}; !reflect.DeepEqual(db.tx.log.calls, want) {
			t.Fatalf("transaction calls = %v, want %v", db.tx.log.calls, want)
		}
		if db.tx.rollbackCtxErr != nil || !db.tx.rollbackDeadline {
			t.Fatalf("rollback context err=%v deadline=%t", db.tx.rollbackCtxErr, db.tx.rollbackDeadline)
		}
	}()
	_, _ = (&Store{DB: db}).Events(t.Context(), Query{})
}

func TestStoreEventsFallsBackToDirectQueryAndGuardsMissingDB(t *testing.T) {
	log := &jitCallLog{}
	db := &jitDirectDB{log: log, rows: &eventTestRows{items: []Event{{ID: "a", Type: "alert"}}}}
	got, err := (&Store{DB: db}).Events(t.Context(), Query{})
	if err != nil || len(got.Items) != 1 || got.Truncated {
		t.Fatalf("direct events = %+v err=%v", got, err)
	}
	if want := []string{"query", "close"}; !reflect.DeepEqual(log.calls, want) {
		t.Fatalf("direct calls = %v, want %v", log.calls, want)
	}
	missing, err := (&Store{}).Events(t.Context(), Query{})
	if !errors.Is(err, errEventsNoDB) || !reflect.DeepEqual(missing, EventsResponse{}) {
		t.Fatalf("missing database = %+v err=%v", missing, err)
	}
}
