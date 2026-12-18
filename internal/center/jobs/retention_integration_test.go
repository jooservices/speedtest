//go:build integration

package jobs

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/jooservices/speedtest/internal/center/db"
	"github.com/jooservices/speedtest/internal/center/db/dbtest"
	"github.com/jooservices/speedtest/internal/shared/config"
	"github.com/jooservices/speedtest/internal/shared/testenv"
)

func openPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	values, err := godotenv.Read(filepath.Join("..", "..", "..", ".env"))
	if err != nil {
		t.Fatal("a configured worktree .env is required")
	}
	testenv.Apply(t, values)
	cfg, err := config.LoadCenter()
	if err != nil {
		t.Fatal("invalid test configuration")
	}
	if err := db.CheckDestructiveAllowed(cfg.AppEnv); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	pool, err := db.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	dbtest.Reset(t, pool)
	t.Cleanup(func() { dbtest.Reset(t, pool) })
	dbtest.MigrateUp(t, pool)
	return pool, ctx
}

var now = time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

// seed inserts one node and n results per day for the given ages in days.
func seed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, perAge int, agesDays ...int) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO nodes (id,name,label,expected_down_mbps,expected_up_mbps,color_slot,host,agent) VALUES ('00000000-0000-4000-8000-000000000a01','n','l',1,1,1,'h','a/1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ip_addresses (ip) VALUES ('203.0.113.5')`); err != nil {
		t.Fatal(err)
	}
	for _, age := range agesDays {
		if _, err := pool.Exec(ctx, `INSERT INTO results (id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,ip,threads)
			SELECT gen_random_uuid(),'00000000-0000-4000-8000-000000000a01',$1::timestamptz - (g || ' seconds')::interval,'ok',1,1,1,1,'{"id":1,"name":"s","city":"c","sponsor":"p"}','203.0.113.5',4
			FROM generate_series(1,$2) g`, now.AddDate(0, 0, -age), perAge); err != nil {
			t.Fatal(err)
		}
	}
}

func count(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM results`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setRetention(t *testing.T, ctx context.Context, pool *pgxpool.Pool, value string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO settings (key,value) VALUES ('retentionDays',$1::jsonb) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, value); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionDeletesOldRowsInSmallBatches(t *testing.T) {
	pool, ctx := openPool(t)
	seed(t, ctx, pool, 25, 1, 40, 100)
	setRetention(t, ctx, pool, "30")
	job := &Retention{DB: pool, Now: func() time.Time { return now }, BatchSize: 10, Pause: time.Millisecond}
	res, err := job.Run(ctx)
	if err != nil || res.Deleted != 50 || res.Batches != 6 || res.RetentionDays != 30 || res.Skipped != "" {
		t.Fatalf("result = %+v err %v (50 old rows in batches of 10 end with a short batch)", res, err)
	}
	if n := count(t, ctx, pool); n != 25 {
		t.Fatalf("%d rows left, want the 25 from yesterday", n)
	}
	if again, err := job.Run(ctx); err != nil || again.Deleted != 0 || again.Batches != 1 {
		t.Fatalf("second run = %+v err %v", again, err)
	}
}

func TestRetentionBoundaryAndSettings(t *testing.T) {
	pool, ctx := openPool(t)
	seed(t, ctx, pool, 3, 364, 366)
	job := &Retention{DB: pool, Now: func() time.Time { return now }, BatchSize: 100}
	res, err := job.Run(ctx)
	if err != nil || res.RetentionDays != DefaultRetentionDays || res.Deleted != 3 || count(t, ctx, pool) != 3 {
		t.Fatalf("default retention: %+v err %v", res, err)
	}
	setRetention(t, ctx, pool, "0")
	if keep, err := job.Run(ctx); err != nil || keep.Deleted != 0 || keep.Skipped == "" || count(t, ctx, pool) != 3 {
		t.Fatalf("0 keeps everything: %+v err %v", keep, err)
	}
	for _, bad := range []string{`-5`, `"thirty"`, `1.5`} {
		setRetention(t, ctx, pool, bad)
		if _, err := job.Run(ctx); err == nil {
			t.Errorf("setting %s accepted", bad)
		}
	}
	if count(t, ctx, pool) != 3 {
		t.Fatal("an invalid setting must delete nothing")
	}
}

// cancelAfterResultBatch runs the real PostgreSQL command and cancels only
// after its result has been acknowledged. Audit deletion cannot trigger it.
type cancelAfterResultBatch struct {
	DB
	cancel context.CancelFunc
}

func (db cancelAfterResultBatch) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := db.DB.Exec(ctx, sql, args...)
	if err == nil && strings.HasPrefix(sql, "DELETE FROM results ") {
		db.cancel()
	}
	return tag, err
}

func waitForRetentionLock(t *testing.T, ctx context.Context, locker pgx.Tx, workerPID uint32) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var blocked bool
		if err := locker.QueryRow(wait, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", int32(workerPID)).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-wait.Done():
			t.Fatal("retention did not reach the held PostgreSQL lock")
		case <-poll.C:
		}
	}
}

func holdRetentionResults(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, func()) {
	t.Helper()
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release := func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := locker.Rollback(cleanup); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Error(err)
		}
	}
	t.Cleanup(release)
	// SHARE blocks DELETE, while still allowing the test to read the fixture.
	if _, err := locker.Exec(ctx, "LOCK TABLE results IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	return locker, release
}

func TestRetentionStopsWhenCancelledAndLoopReturns(t *testing.T) {
	type resultCounts struct {
		batches   int
		deleted   int64
		remaining int
	}
	for _, tc := range []struct {
		name              string
		cancelAfterCommit bool
		want              resultCounts
	}{
		{name: "before first commit", want: resultCounts{remaining: 20}},
		{name: "after first commit", cancelAfterCommit: true, want: resultCounts{batches: 1, deleted: 5, remaining: 15}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, ctx := openPool(t)
			seed(t, ctx, pool, 20, 400)
			setRetention(t, ctx, pool, "30")
			locker, releaseLock := holdRetentionResults(t, ctx, pool)
			worker, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			workerPID := worker.Conn().PgConn().PID()

			cancelled, cancel := context.WithCancel(ctx)
			job := &Retention{DB: worker, Now: func() time.Time { return now }, BatchSize: 5, Pause: time.Hour}
			onBlocked := cancel
			if tc.cancelAfterCommit {
				job.DB = cancelAfterResultBatch{DB: worker, cancel: cancel}
				onBlocked = releaseLock
			}
			finished := make(chan struct{})
			var res Result
			var runErr error
			go func() {
				defer close(finished)
				defer worker.Release()
				res, runErr = job.Run(cancelled)
			}()
			t.Cleanup(func() {
				cancel()
				releaseLock()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("retention worker did not stop during cleanup")
				}
			})
			waitForRetentionLock(t, ctx, locker, workerPID)
			onBlocked()
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
				t.Fatal("retention did not return after the lock handoff")
			}
			got := resultCounts{batches: res.Batches, deleted: res.Deleted, remaining: count(t, ctx, pool)}
			if got != tc.want || !errors.Is(runErr, context.Canceled) {
				t.Fatalf("cancelled run: got %+v, error %v, want %+v and context cancellation", got, runErr, tc.want)
			}
			t.Logf("PostgreSQL delete lock observed; batches=%d deleted=%d remaining=%d", got.batches, got.deleted, got.remaining)
		})
	}
	testRetentionLoopCancellation(t)
}

func testRetentionLoopCancellation(t *testing.T) {
	t.Helper()
	t.Run("loop returns after cancellation", func(t *testing.T) {
		done := make(chan struct{})
		loopCtx, stop := context.WithCancel(t.Context())
		defer stop()
		job := &Retention{}
		go func() { job.Loop(loopCtx); close(done) }()
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Loop did not return after cancellation")
		}
	})
}

func TestJobRegistryRecordsAndReadsStatus(t *testing.T) {
	pool, ctx := openPool(t)
	id, err := Start(ctx, pool, "test-job")
	if err != nil {
		t.Fatal(err)
	}
	registry := &Registry{DB: pool}
	job, err := registry.Get(ctx, id)
	if err != nil || job["status"] != StatusRunning || job["error"] != nil || job["id"] != id {
		t.Fatalf("running job = %v %v", job, err)
	}
	if err := Finish(ctx, pool, id, nil); err != nil {
		t.Fatal(err)
	}
	if job, _ = registry.Get(ctx, id); job["status"] != StatusSucceeded {
		t.Fatalf("finished job = %v", job)
	}
	failed, _ := Start(ctx, pool, "test-job")
	if err := Finish(ctx, pool, failed, context.DeadlineExceeded); err != nil {
		t.Fatal(err)
	}
	if job, _ = registry.Get(ctx, failed); job["status"] != StatusFailed || job["error"] == nil || job["error"] == context.DeadlineExceeded.Error() {
		t.Fatalf("failed job must carry a safe message: %v", job)
	}
	if _, err := registry.Get(ctx, "00000000-0000-4000-8000-0000000000ff"); err != ErrNotFound {
		t.Fatalf("unknown job = %v", err)
	}
}

// A result just inside the window is kept and one just outside is deleted: guards against a cutoff
// that is off by a day in either direction.
func TestRetentionCutoffIsExactlyTheConfiguredDays(t *testing.T) {
	pool, ctx := openPool(t)
	seed(t, ctx, pool, 1, 1)
	setRetention(t, ctx, pool, "30")
	for name, age := range map[string]string{"inside": "29 days 23 hours", "outside": "30 days 1 hour"} {
		if _, err := pool.Exec(ctx, `INSERT INTO results (id,node_id,ts,status,down_mbps,up_mbps,ping_ms,server_id,server,ip,threads)
			VALUES (gen_random_uuid(),'00000000-0000-4000-8000-000000000a01',$1::timestamptz - $2::interval,'ok',1,1,1,1,'{"id":1,"name":"s","city":"c","sponsor":"p"}','203.0.113.5',4)`, now, age); err != nil {
			t.Fatal(name, err)
		}
	}
	res, err := (&Retention{DB: pool, Now: func() time.Time { return now }, BatchSize: 100}).Run(ctx)
	if err != nil || res.Deleted != 1 || count(t, ctx, pool) != 2 {
		t.Fatalf("deleted %d, %d left (want only the row older than 30 days gone): err %v", res.Deleted, count(t, ctx, pool), err)
	}
}

// The owner's change log is pruned with the same cut-off as results, and kept with "keep everything".
func TestRetentionAlsoPrunesTheAuditLog(t *testing.T) {
	pool, ctx := openPool(t)
	seed(t, ctx, pool, 1, 1)
	setRetention(t, ctx, pool, "30")
	for name, age := range map[string]string{"inside": "29 days", "outside": "31 days"} {
		if _, err := pool.Exec(ctx, `INSERT INTO audit_log(id,ts,actor,action) VALUES (gen_random_uuid(), $1::timestamptz - $2::interval, 'owner', $3)`, now, age, name); err != nil {
			t.Fatal(err)
		}
	}
	res, err := (&Retention{DB: pool, Now: func() time.Time { return now }, BatchSize: 100}).Run(ctx)
	if err != nil || res.AuditDeleted != 1 {
		t.Fatalf("result %+v err %v", res, err)
	}
	var left []string
	rows, _ := pool.Query(ctx, `SELECT action FROM audit_log`)
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		left = append(left, a)
	}
	if len(left) != 1 || left[0] != "inside" {
		t.Fatalf("audit entries left: %v", left)
	}
	setRetention(t, ctx, pool, "0")
	if res, err := (&Retention{DB: pool, Now: func() time.Time { return now.AddDate(5, 0, 0) }, BatchSize: 100}).Run(ctx); err != nil || res.AuditDeleted != 0 {
		t.Fatalf("keep-everything run: %+v %v", res, err)
	}
}

func TestRetentionObserverIntegration(t *testing.T) {
	pool, ctx := openPool(t)
	var outcomes []bool
	var completed []Result
	r := &Retention{DB: pool, ObserveRun: func(ok bool) { outcomes = append(outcomes, ok) }, OnComplete: func(_ context.Context, result Result) error {
		completed = append(completed, result)
		return nil
	}}
	if _, err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if len(completed) != 1 || completed[0].RetentionDays != DefaultRetentionDays {
		t.Fatalf("retention completion events = %+v", completed)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.Run(cancelled); err == nil {
		t.Fatal("cancelled run succeeded")
	}
	if len(outcomes) != 2 || !outcomes[0] || outcomes[1] {
		t.Fatal(outcomes)
	}
}
