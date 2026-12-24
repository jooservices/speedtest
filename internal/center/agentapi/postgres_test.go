package agentapi

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type testRow struct {
	values []any
	err    error
}

func (r testRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, value := range r.values {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(value))
	}
	return nil
}

type testRows struct {
	pgx.Rows
	rows  []testRow
	index int
	err   error
}

func (r *testRows) Next() bool             { r.index++; return r.index <= len(r.rows) }
func (r *testRows) Scan(dest ...any) error { return r.rows[r.index-1].Scan(dest...) }
func (r *testRows) Close()                 {}
func (r *testRows) Err() error             { return r.err }

type testDB struct {
	Database
	beginErr, queryErr error
	tx                 *testTx
	row                pgx.Row
	rows               pgx.Rows
}

func (d testDB) Begin(context.Context) (pgx.Tx, error)                   { return d.tx, d.beginErr }
func (d testDB) QueryRow(context.Context, string, ...any) pgx.Row        { return d.row }
func (d testDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return d.rows, d.queryErr }

type testTx struct {
	pgx.Tx
	execErrors []error
	execs      []string
	execIndex  int
	inserted   bool
	row        pgx.Row
	commitErr  error
	rollback   bool
}

func (t *testTx) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	t.execs = append(t.execs, query)
	index := t.execIndex
	t.execIndex++
	if index < len(t.execErrors) && t.execErrors[index] != nil {
		return pgconn.CommandTag{}, t.execErrors[index]
	}
	n := "0"
	if t.inserted {
		n = "1"
	}
	return pgconn.NewCommandTag("INSERT 0 " + n), nil
}

type testBatchResults struct {
	pgx.BatchResults
	tx      *testTx
	ctx     context.Context
	queries []*pgx.QueuedQuery
	err     error
}

func (t *testTx) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	return &testBatchResults{tx: t, ctx: ctx, queries: batch.QueuedQueries}
}
func (b *testBatchResults) Exec() (pgconn.CommandTag, error) {
	if b.err != nil {
		return pgconn.CommandTag{}, b.err
	}
	if len(b.queries) == 0 {
		return pgconn.CommandTag{}, errors.New("no batch statements remain")
	}
	query := b.queries[0]
	b.queries = b.queries[1:]
	tag, err := b.tx.Exec(b.ctx, query.SQL, query.Arguments...)
	b.err = err
	return tag, err
}
func (b *testBatchResults) Close() error {
	for len(b.queries) > 0 && b.err == nil {
		_, _ = b.Exec()
	}
	return b.err
}

func (t *testTx) QueryRow(context.Context, string, ...any) pgx.Row { return t.row }
func (t *testTx) Commit(context.Context) error                     { return t.commitErr }
func (t *testTx) Rollback(context.Context) error                   { t.rollback = true; return nil }

type testHook struct {
	called int
	err    error
}

type batchTestHook struct {
	testHook
	prepared int
	err      error
}

func (h *batchTestHook) PrepareResultBatch(ctx context.Context, _ string, _ []Result) (context.Context, error) {
	h.prepared++
	if h.err != nil {
		return ctx, h.err
	}
	return context.WithValue(ctx, batchMarkerKey{}, true), nil
}

func (h *testHook) AfterResultStored(context.Context, pgx.Tx, string, Result) error {
	h.called++
	return h.err
}
func commandRow(status string) testRow {
	return testRow{values: []any{"00000000-0000-4000-8000-000000000001", "node", "run_now", (*string)(nil), (*string)(nil), status, time.Now(), (*time.Time)(nil), "", float64(0), (*string)(nil), (*string)(nil)}}
}

func TestScanCommandOptionalEngine(t *testing.T) {
	row := commandRow("pending")
	command, err := scanCommand(row)
	if err != nil || command.Engine != "" {
		t.Fatalf("legacy command engine=%q err=%v", command.Engine, err)
	}
	engine := "librespeed"
	row.values[3] = &engine
	command, err = scanCommand(row)
	if err != nil || command.Engine != "librespeed" {
		t.Fatalf("engine command engine=%q err=%v", command.Engine, err)
	}
}
func TestPostgresSaveFailuresAndHook(t *testing.T) {
	ctx := t.Context()
	failure := errors.New("database unavailable")
	r, err := ParseResult([]byte(validResult))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name      string
		db        testDB
		hook      *testHook
		want      error
		duplicate bool
	}{
		{"begin", testDB{beginErr: failure}, nil, failure, false},
		{"node lock", testDB{tx: &testTx{execErrors: []error{failure}}}, nil, failure, false},
		{"ip insert", testDB{tx: &testTx{execErrors: []error{nil, failure}}}, nil, failure, false},
		{"result insert", testDB{tx: &testTx{execErrors: []error{nil, nil, failure}}}, nil, failure, false},
		{"compare query", testDB{tx: &testTx{row: testRow{err: failure}}}, nil, failure, false},
		{"conflict", testDB{tx: &testTx{row: testRow{values: []any{false}}}}, nil, ErrConflict, false},
		{"duplicate", testDB{tx: &testTx{row: testRow{values: []any{true}}}}, &testHook{}, nil, true},
		{"insert and hook", testDB{tx: &testTx{inserted: true}}, &testHook{}, nil, false},
		{"hook rollback", testDB{tx: &testTx{inserted: true}}, &testHook{err: failure}, failure, false},
		{"commit", testDB{tx: &testTx{inserted: true, commitErr: failure}}, nil, failure, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Postgres{Pool: tc.db}
			if tc.hook != nil {
				s.Hook = tc.hook
			}
			duplicate, err := s.SaveResult(ctx, "node", r)
			if !errors.Is(err, tc.want) || duplicate != tc.duplicate {
				t.Fatal(duplicate, err)
			}
			if tc.hook != nil {
				want := 0
				if tc.db.tx.inserted {
					want = 1
				}
				if tc.hook.called != want {
					t.Fatal("hook invocation", tc.hook.called)
				}
			}
		})
	}
	if jsonValue(nil) != nil {
		t.Fatal("nil JSON")
	}
}
func TestPostgresSaveNullIPStillRunsAlertHook(t *testing.T) {
	errorMessage := "speedtest: no_route"
	tx := &testTx{inserted: true}
	hook := &testHook{}
	store := &Postgres{Pool: testDB{tx: tx}, Hook: hook}
	r := Result{ID: "00000000-0000-4000-8000-000000000001", TS: "2026-11-03T10:00:00Z", Status: "failed", Error: &errorMessage, Threads: 1, Raw: []byte(`{}`)}
	duplicate, err := store.SaveResult(t.Context(), "node", r)
	if err != nil || duplicate {
		t.Fatal(duplicate, err)
	}
	if len(tx.execs) != 2 || !strings.Contains(tx.execs[0], "FROM nodes WHERE id=$1 FOR NO KEY UPDATE") || !strings.HasPrefix(tx.execs[1], "INSERT INTO results") {
		t.Fatal("NULL IP performed address work or omitted per-node serialization", tx.execs)
	}
	if hook.called != 1 {
		t.Fatal("NULL IP did not invoke the alert hook", hook.called)
	}
}

func TestResultHookChainOrderAndFailure(t *testing.T) {
	first, second := &testHook{}, &testHook{}
	chain := ResultHookChain{first, nil, second}
	if err := chain.AfterResultStored(t.Context(), nil, "node", Result{}); err != nil || first.called != 1 || second.called != 1 {
		t.Fatalf("successful chain = %v, calls %d/%d", err, first.called, second.called)
	}
	failure := errors.New("hook failed")
	first, second = &testHook{err: failure}, &testHook{}
	if err := (ResultHookChain{first, second}).AfterResultStored(t.Context(), nil, "node", Result{}); !errors.Is(err, failure) || first.called != 1 || second.called != 0 {
		t.Fatalf("failed chain = %v, calls %d/%d", err, first.called, second.called)
	}
}

type orderDB struct {
	testDB
	began bool
}

func (d *orderDB) Begin(context.Context) (pgx.Tx, error) {
	d.began = true
	return d.tx, d.beginErr
}

type lookupHook struct {
	testHook
	db       *orderDB
	calls    int
	before   bool
	released int
}

func (h *lookupHook) LookupAddress(context.Context, QueryRower, string, string) (context.Context, func(), error) {
	h.calls++
	h.before = !h.db.began
	return context.Background(), func() { h.released++ }, nil
}

func TestLookupAddressPrecedesBegin(t *testing.T) {
	db := &orderDB{testDB: testDB{tx: &testTx{inserted: true}}}
	hook := &lookupHook{db: db}
	r, err := ParseResult([]byte(validResult))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = (&Postgres{Pool: db, Hook: ResultHookChain{hook}}).SaveResult(t.Context(), "node", r); err != nil {
		t.Fatal(err)
	}
	if hook.calls != 1 || !hook.before || hook.called != 1 || hook.released != 1 {
		t.Fatalf("lookup calls=%d before begin=%v hook=%d released=%d", hook.calls, hook.before, hook.called, hook.released)
	}
}

func TestResultHookBatchPreparation(t *testing.T) {
	hook := &batchTestHook{}
	ctx, err := (ResultHookChain{hook}).PrepareResultBatch(context.Background(), "node", []Result{{Status: "ok"}})
	if err != nil || hook.prepared != 1 || ctx.Value(batchMarkerKey{}) != true {
		t.Fatalf("chain prepare: calls=%d err=%v", hook.prepared, err)
	}
	store := &Postgres{Hook: hook}
	ctx, err = store.PrepareResultBatch(context.Background(), "node", nil)
	if err != nil || hook.prepared != 2 || ctx.Value(batchMarkerKey{}) != true {
		t.Fatalf("store prepare: calls=%d err=%v", hook.prepared, err)
	}
	failed := &batchTestHook{err: errors.New("prepare failed")}
	if _, err := (ResultHookChain{failed}).PrepareResultBatch(context.Background(), "node", nil); err == nil {
		t.Fatal("batch preparation failure ignored")
	}
}
func TestPostgresConfigAndHeartbeat(t *testing.T) {
	base := []any{"node", "edge", float64(300), float64(100), 4, (*int)(nil), "", (*string)(nil), false, int64(1), 30, 0, true, int64(1), []byte(`{}`), "ookla", []byte(`[{"engine":"ookla","interval":30,"offset":0,"enabled":true}]`)}
	s := &Postgres{Pool: testDB{row: testRow{values: base}}}
	cfg, err := s.Config(t.Context(), "node")
	if err != nil || cfg["server"] != "auto" || cfg["engine"] != "ookla" {
		t.Fatal(cfg, err)
	}
	pinned := 42
	base[5] = &pinned
	base[14] = []byte(`{"engine":"librespeed"}`)
	base[15] = "librespeed"
	cfg, err = s.Config(t.Context(), "node")
	if err != nil || cfg["server"] != 42 || cfg["engine"] != "librespeed" {
		t.Fatal(cfg, err)
	}
	base[14] = []byte(`not JSON`)
	if _, err = s.Config(t.Context(), "node"); err == nil {
		t.Fatal("bad settings accepted")
	}
	for _, failure := range []error{pgx.ErrNoRows, errors.New("database unavailable")} {
		s.Pool = testDB{row: testRow{err: failure}, tx: &testTx{row: testRow{err: failure}}}
		want := failure
		if errors.Is(failure, pgx.ErrNoRows) {
			want = ErrNotFound
		}
		if _, err = s.Config(t.Context(), "node"); !errors.Is(err, want) {
			t.Fatal(err)
		}
		if _, err = s.Heartbeat(t.Context(), "node", Heartbeat{}); !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
	s.Pool = testDB{beginErr: errors.New("begin failed")}
	if _, err = s.Heartbeat(t.Context(), "node", Heartbeat{}); err == nil {
		t.Fatal("heartbeat begin failure ignored")
	}
	now := time.Now()
	s.Pool = testDB{tx: &testTx{row: testRow{values: []any{now}}}}
	if received, err := s.Heartbeat(t.Context(), "node", Heartbeat{Agent: "v1"}); err != nil || !received.Equal(now) {
		t.Fatal(received, err)
	}
}
func TestPostgresCommandsAndAckFailures(t *testing.T) {
	failure := errors.New("database unavailable")
	for _, tc := range []struct {
		db     testDB
		want   error
		length int
	}{
		{testDB{queryErr: failure}, failure, 0},
		{testDB{rows: &testRows{}}, nil, 0},
		{testDB{rows: &testRows{rows: []testRow{commandRow("pending")}}}, nil, 1},
		{testDB{rows: &testRows{rows: []testRow{{err: failure}}}}, failure, 0},
		{testDB{rows: &testRows{err: failure}}, failure, 0},
	} {
		commands, err := (&Postgres{Pool: tc.db}).Commands(t.Context(), "node")
		if !errors.Is(err, tc.want) || len(commands) != tc.length {
			t.Fatal(commands, err)
		}
	}
	for _, tc := range []struct {
		db   testDB
		ack  Ack
		want error
	}{
		{testDB{beginErr: failure}, Ack{}, failure},
		{testDB{tx: &testTx{row: testRow{err: pgx.ErrNoRows}}}, Ack{}, ErrNotFound},
		{testDB{tx: &testTx{row: testRow{err: failure}}}, Ack{}, failure},
		{testDB{tx: &testTx{row: commandRow("succeeded")}}, Ack{Status: "failed"}, ErrConflict},
		{testDB{tx: &testTx{row: commandRow("succeeded")}}, Ack{Status: "succeeded"}, nil},
		{testDB{tx: &testTx{row: commandRow("pending")}}, Ack{Status: "running"}, nil},
		{testDB{tx: &testTx{row: commandRow("pending"), commitErr: failure}}, Ack{Status: "running"}, failure},
	} {
		_, err := (&Postgres{Pool: tc.db}).Ack(t.Context(), "node", "id", tc.ack)
		if !errors.Is(err, tc.want) {
			t.Fatal(err)
		}
	}
	// The first row succeeds and the UPDATE can fail independently.
	for _, failure := range []error{&pgconn.PgError{Code: "23503"}, errors.New("update failed")} {
		tx := &sequencedTx{testTx: testTx{}, rows: []pgx.Row{commandRow("pending"), testRow{err: failure}}}
		_, err := (&Postgres{Pool: sequenceDB{tx: tx}}).Ack(t.Context(), "node", "id", Ack{Status: "running"})
		want := failure
		var pgErr *pgconn.PgError
		if errors.As(failure, &pgErr) {
			want = ErrInvalid
		}
		if !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
	now := time.Now()
	row := commandRow("succeeded")
	row.values[7] = &now
	if c, err := scanCommand(row); err != nil || c.AckedAt.Location() != time.UTC {
		t.Fatal(c, err)
	}
}

type sequencedTx struct {
	testTx
	rows  []pgx.Row
	index int
}

func (t *sequencedTx) QueryRow(context.Context, string, ...any) pgx.Row {
	row := t.rows[t.index]
	t.index++
	return row
}

type sequenceDB struct {
	Database
	tx pgx.Tx
}

func (d sequenceDB) Begin(context.Context) (pgx.Tx, error) { return d.tx, nil }

func TestResolveMissingServerIDOnlyAssignsStorableCatalogIDs(t *testing.T) {
	for _, tc := range []struct {
		catalog int64
		want    bool
	}{{0, false}, {-1, false}, {2147483648, false}, {1, true}, {2147483647, true}} {
		value := tc.catalog
		result := Result{Server: &Server{Name: "S", Host: "h.example"}}
		if err := resolveMissingServerID(t.Context(), &testTx{row: testRow{values: []any{&value}}}, "node", &result); err != nil {
			t.Fatal(err)
		}
		assigned := result.ServerID != nil && result.Server.ID != nil && int64(*result.ServerID) == tc.catalog
		nestedMatches := assigned && *result.Server.ID == *result.ServerID
		if nestedMatches != tc.want || (!tc.want && (result.ServerID != nil || result.Server.ID != nil)) {
			t.Fatalf("catalog ID %d (want assigned=%t): serverId=%v nested=%v", tc.catalog, tc.want, result.ServerID, result.Server.ID)
		}
	}
}
