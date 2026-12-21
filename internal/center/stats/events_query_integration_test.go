//go:build integration

package stats

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const eventsParityResults = 400

// eventsJITProbe wraps the real pool and records the jit setting of the session
// that is about to run the events query. It can also cancel the caller context
// or fail the statement at that point, which is inside the events transaction.
type eventsJITProbe struct {
	*pgxpool.Pool
	settings    []string
	beforeQuery func()
	fail        bool
}

type eventsJITProbeTx struct {
	pgx.Tx
	probe *eventsJITProbe
}

func (p *eventsJITProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.run(ctx, p.Pool, sql, args)
}

func (p *eventsJITProbe) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &eventsJITProbeTx{Tx: tx, probe: p}, nil
}

func (tx *eventsJITProbeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return tx.probe.run(ctx, tx.Tx, sql, args)
}

func (p *eventsJITProbe) run(ctx context.Context, session DB, sql string, args []any) (pgx.Rows, error) {
	var setting string
	if err := session.QueryRow(ctx, "SHOW jit").Scan(&setting); err != nil {
		return nil, fmt.Errorf("show jit before events query: %w", err)
	}
	p.settings = append(p.settings, setting)
	if p.beforeQuery != nil {
		p.beforeQuery()
	}
	if p.fail {
		return session.Query(ctx, "SELECT 1/0")
	}
	return session.Query(ctx, sql, args...)
}

func seedEventsParityFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) Query {
	t.Helper()
	const nodeID = "00000000-0000-4000-8000-00000000e001"
	end := time.Now().UTC().Truncate(time.Second)
	start := end.Add(-eventsParityResults * time.Hour)
	statements := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO ip_addresses(ip) VALUES ('192.0.2.10'::inet),('192.0.2.20'::inet)`, nil},
		{`INSERT INTO nodes(id,name,expected_down_mbps,expected_up_mbps) VALUES ($1,'Events parity',100,20)`, []any{nodeID}},
		{`INSERT INTO results(id,node_id,ts,status,ip,threads,error,engine,engine_isp)
SELECT gen_random_uuid(), $1::uuid, $2::timestamptz + n * interval '1 hour', 'failed',
       CASE WHEN n % 2 = 0 THEN '192.0.2.10'::inet ELSE '192.0.2.20'::inet END, 4, 'events parity fixture',
       'ookla', CASE WHEN n % 2 = 0 THEN 'Carrier A' ELSE 'Carrier B' END
FROM generate_series(0, $3::int - 1) AS n`, []any{nodeID, start, eventsParityResults}},
		{`INSERT INTO alert_events(id,node_id,severity,ts,title,detail,trigger_result_id)
SELECT gen_random_uuid(),node_id,'info',ts + interval '1 second','Parity alert','Linked result',id
FROM results ORDER BY ts DESC,id LIMIT 20`, nil},
		{`ANALYZE results, nodes, alert_events, ip_addresses`, nil},
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatalf("seed events parity fixture: %v", err)
		}
	}
	return Query{NodeIDs: []string{nodeID}, NodesSet: true, Engine: "ookla", From: start, To: end.Add(time.Hour)}
}

// openJITOnSession opens a separate single-connection pool whose session starts
// with jit=on as a startup parameter. The checks then do not depend on the server
// setting, and no
// global setting changes.
func openJITOnSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Pool, uint32) {
	t.Helper()
	config := pool.Config()
	config.MaxConns, config.MinConns = 1, 0
	if config.ConnConfig.RuntimeParams == nil {
		config.ConnConfig.RuntimeParams = map[string]string{}
	}
	config.ConnConfig.RuntimeParams["jit"] = "on"
	single, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("open jit-on single-connection pool failed (%T)", err)
	}
	t.Cleanup(single.Close)
	pid := eventsSessionPID(t, ctx, single)
	assertEventsSession(t, ctx, single, pid, "on")
	return single, pid
}

func directEvents(t *testing.T, ctx context.Context, pool *pgxpool.Pool, q Query) EventsResponse {
	t.Helper()
	rows, err := pool.Query(ctx, eventsSQL, q.nodeIDs(), q.From, q.To, q.Engine, q.ISP)
	if err != nil {
		t.Fatalf("direct events query: %v", err)
	}
	defer rows.Close()
	want, err := collectEvents(rows)
	if err != nil {
		t.Fatalf("direct events decode: %v", err)
	}
	return want
}

func assertEventsOrderedAndLabelled(t *testing.T, items []Event) {
	t.Helper()
	seen := map[string]bool{}
	for i, item := range items {
		seen[item.Type] = true
		if item.Label == "" {
			t.Fatalf("event %s has an empty label", item.ID)
		}
		if i == 0 {
			continue
		}
		prev := items[i-1]
		if prev.TS.Before(item.TS) || (prev.TS.Equal(item.TS) && prev.Type > item.Type) {
			t.Fatalf("events %d and %d break ts DESC,type order", i-1, i)
		}
	}
	for _, kind := range []string{"alert", "ip_change", "isp_change"} {
		if !seen[kind] {
			t.Fatalf("capped events contain no %s", kind)
		}
	}
}

func eventsSessionPID(t *testing.T, ctx context.Context, pool *pgxpool.Pool) uint32 {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire events session: %v", err)
	}
	defer conn.Release()
	return conn.Conn().PgConn().PID()
}

func assertEventsSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, wantPID uint32, wantJIT string) {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire reused session: %v", err)
	}
	defer conn.Release()
	var setting string
	if err := conn.QueryRow(ctx, "SHOW jit").Scan(&setting); err != nil {
		t.Fatalf("show jit on reused session: %v", err)
	}
	pgConn := conn.Conn().PgConn()
	if setting != wantJIT || pgConn.TxStatus() != 'I' || pgConn.PID() != wantPID {
		t.Fatalf("reused session jit=%q txStatus=%c pid=%d, want %s/I/%d", setting, pgConn.TxStatus(), pgConn.PID(), wantJIT, wantPID)
	}
}

func TestEventsAC2DisableJITAndMatchDirectQueryAtCap(t *testing.T) {
	pool, ctx, _ := openStatsIntegrationStore(t)
	query := seedEventsParityFixture(t, ctx, pool)
	single, pid := openJITOnSession(t, ctx, pool)
	probe := &eventsJITProbe{Pool: single}
	got, err := (&Store{DB: probe}).Events(ctx, query)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if !reflect.DeepEqual(probe.settings, []string{"off"}) {
		t.Fatalf("jit seen by the events query = %v, want [off] in its own transaction", probe.settings)
	}
	want := directEvents(t, ctx, pool, query)
	if len(got.Items) != MaxEvents || !got.Truncated || !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %d items truncated=%t; direct query = %d items truncated=%t; parity=%t",
			len(got.Items), got.Truncated, len(want.Items), want.Truncated, reflect.DeepEqual(got, want))
	}
	assertEventsOrderedAndLabelled(t, got.Items)
	assertEventsSession(t, ctx, single, pid, "on")
	filtered, emptyEngine, wrongEngine := query, query, query
	filtered.ISP = "Carrier A"
	emptyEngine.Engine, wrongEngine.Engine = "", "no-such-engine"
	for _, variant := range []struct {
		name  string
		query Query
	}{{"Ookla, Carrier A", filtered}, {"empty engine", emptyEngine}, {"wrong engine", wrongEngine}} {
		got, err := (&Store{DB: single}).Events(ctx, variant.query)
		want := directEvents(t, ctx, pool, variant.query)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: events err=%v items=%d, direct query items=%d", variant.name, err, len(got.Items), len(want.Items))
		}
	}
	assertFilteredEventsNeverPrepared(t, ctx, single, filtered)
}

// assertFilteredEventsNeverPrepared runs the filtered events query past the
// server's five custom-plan executions on the same session. It then checks that
// pg_prepared_statements holds no named statement for the events SQL. Only
// named statements can switch to a generic plan, and the unnamed statement is
// never listed in that view.
func assertFilteredEventsNeverPrepared(t *testing.T, ctx context.Context, session *pgxpool.Pool, filtered Query) {
	t.Helper()
	for run := 1; run <= 6; run++ {
		if _, err := (&Store{DB: session}).Events(ctx, filtered); err != nil {
			t.Fatalf("filtered events run %d: %v", run, err)
		}
	}
	var named int64
	err := session.QueryRow(ctx, "SELECT count(*) FROM pg_prepared_statements WHERE statement = $1", eventsSQL).Scan(&named)
	if err != nil {
		t.Fatalf("read pg_prepared_statements: %v", err)
	}
	if named != 0 {
		t.Fatalf("events SQL has %d named prepared statements on the session, want 0", named)
	}
}

func presetEventsSessionJIT(t *testing.T, presetOff bool, exec func(string) error) string {
	t.Helper()
	if !presetOff {
		return "on"
	}
	if err := exec(`SET jit = off`); err != nil {
		t.Fatalf("preset session jit: %v", err)
	}
	return "off"
}

func assertEventsJITRun(t *testing.T, err error, settings []string, wantErr, canceled bool) {
	t.Helper()
	if (err != nil) != wantErr || (canceled && !errors.Is(err, context.Canceled)) || !reflect.DeepEqual(settings, []string{"off"}) {
		t.Fatalf("events err=%v jit=%v; want error %t and jit [off] inside the events transaction", err, settings, wantErr)
	}
}

func TestEventsAC3RestoreSessionOnReusedConnection(t *testing.T) {
	pool, ctx, _ := openStatsIntegrationStore(t)
	query := seedEventsParityFixture(t, ctx, pool)
	single, pid := openJITOnSession(t, ctx, pool)
	exec := func(sql string) error { _, err := single.Exec(ctx, sql); return err }
	for _, tc := range []struct {
		name      string
		fail      bool
		cancel    bool
		presetOff bool
		wantErr   bool
	}{
		{name: "AC3 success"},
		{name: "AC3 failure", fail: true, wantErr: true},
		{name: "AC3 cancellation", cancel: true, wantErr: true},
		// Negative control: jit that is already off must stay off. This catches a
		// reset that forces jit on instead of restoring the prior session state.
		{name: "AC3 pre-existing jit off", presetOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantJIT := presetEventsSessionJIT(t, tc.presetOff, exec)
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			probe := &eventsJITProbe{Pool: single, fail: tc.fail}
			if tc.cancel {
				probe.beforeQuery = cancel
			}
			_, err := (&Store{DB: probe}).Events(runCtx, query)
			assertEventsJITRun(t, err, probe.settings, tc.wantErr, tc.cancel)
			assertEventsSession(t, ctx, single, pid, wantJIT)
			if tc.presetOff {
				if _, err := single.Exec(ctx, `RESET jit`); err != nil {
					t.Fatalf("reset session jit: %v", err)
				}
				assertEventsSession(t, ctx, single, pid, "on")
			}
		})
	}
}

func TestEventsAC3NestedCallerTransactionKeepsPriorState(t *testing.T) {
	pool, ctx, _ := openStatsIntegrationStore(t)
	query := seedEventsParityFixture(t, ctx, pool)
	single, pid := openJITOnSession(t, ctx, pool)
	tx, err := single.Begin(ctx)
	if err != nil {
		t.Fatalf("begin caller transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	got, err := (&Store{DB: tx}).Events(ctx, query)
	var setting string
	if scanErr := tx.QueryRow(ctx, "SHOW jit").Scan(&setting); err != nil || scanErr != nil || setting != "on" {
		t.Fatalf("events err=%v; caller transaction jit=%q err=%v, want prior on and usable", err, setting, scanErr)
	}
	if want := directEvents(t, ctx, pool, query); !reflect.DeepEqual(got, want) {
		t.Fatalf("events in caller transaction = %d items, direct query = %d", len(got.Items), len(want.Items))
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback caller transaction: %v", err)
	}
	assertEventsSession(t, ctx, single, pid, "on")
}
