//go:build integration

package notify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	trServiceID    = "40000000-0000-4000-8000-000000000001"
	trUncertainID  = "40000000-0000-4000-8000-000000000002"
	trReceiptID    = "40000000-0000-4000-8000-000000000003"
	trReceipt2ID   = "40000000-0000-4000-8000-000000000004"
	trFirstFailID  = "40000000-0000-4000-8000-000000000005"
	trSecondFailID = "40000000-0000-4000-8000-000000000006"
)

// trSettle persists one settlement in its own transaction and rolls back on any error.
func trSettle(ctx context.Context, p *pgxpool.Pool, d Delivery, o settleOutcome, now time.Time) error {
	tx, err := p.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := persistSettlement(ctx, tx, d, o, 0, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func trMustSettle(t *testing.T, p *pgxpool.Pool, d Delivery, o settleOutcome, now time.Time) {
	t.Helper()
	if err := trSettle(t.Context(), p, d, o, now); err != nil {
		t.Fatalf("settle %s->%s: %v", d.Status, o.status, err)
	}
}

func trMustBeStale(t *testing.T, p *pgxpool.Pool, d Delivery, o settleOutcome, now time.Time) {
	t.Helper()
	if err := trSettle(t.Context(), p, d, o, now); !errors.Is(err, ErrStaleSettlement) {
		t.Fatalf("stale settle %s->%s: %v", d.Status, o.status, err)
	}
}

func trExpectSubmitted(t *testing.T, p *pgxpool.Pool, id, status string, submittedAt time.Time) {
	t.Helper()
	var got string
	var at *time.Time
	if err := p.QueryRow(t.Context(), `SELECT status,submitted_at FROM notification_deliveries WHERE id=$1`, id).Scan(&got, &at); err != nil {
		t.Fatal(err)
	}
	if got != status || at == nil || !at.Equal(submittedAt) {
		t.Fatalf("delivery %s status=%s submitted_at=%v, want %s %v", id, got, at, status, submittedAt)
	}
}

func trStatus(t *testing.T, p *pgxpool.Pool, id string) string {
	t.Helper()
	var status string
	if err := p.QueryRow(t.Context(), `SELECT status FROM notification_deliveries WHERE id=$1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func trTotal(t *testing.T, p *pgxpool.Pool, outcome string) int64 {
	t.Helper()
	var total int64
	if err := p.QueryRow(t.Context(), `SELECT total FROM notification_delivery_transitions WHERE outcome=$1`, outcome).Scan(&total); err != nil {
		t.Fatal(err)
	}
	return total
}

// trExpectFailures checks the durable failed counter against the surviving failed rows.
func trExpectFailures(t *testing.T, p *pgxpool.Pool, total, rows int64) {
	t.Helper()
	var got int64
	if err := p.QueryRow(t.Context(), `SELECT count(*) FROM notification_deliveries WHERE status='failed'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if counter := trTotal(t, p, "failed"); counter != total || got != rows {
		t.Fatalf("failed counter=%d rows=%d, want %d %d", counter, got, total, rows)
	}
}

func trInsertExpired(t *testing.T, p *pgxpool.Pool, id string, now time.Time) {
	t.Helper()
	created := now.Add(-25 * time.Hour)
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,created_at,next_attempt_at) VALUES($1,'webhook','pending',$2,$2)`, id, created)
}

// trExpiryWorker never reaches the provider: every delivery it sees is past the 24 hour deadline.
func trExpiryWorker(t *testing.T, p *pgxpool.Pool, now *time.Time) *Store {
	t.Helper()
	return &Store{DB: p, Settings: preferences(t, p, "http://127.0.0.1:9/unused"), Sender: &Transport{}, Now: func() time.Time { return *now }}
}

func trDispatchOnce(t *testing.T, worker *Store) {
	t.Helper()
	if ok, err := worker.Dispatch(t.Context()); !ok || err != nil {
		t.Fatalf("dispatch: %t %v", ok, err)
	}
}

func TestAC2SubmittedAtDurableAndTerminalSettlementsNeverRevert(t *testing.T) {
	p, ctx := database(t)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,service_route,service_may_have_posted,created_at,next_attempt_at) VALUES($1,'telegram','pending',true,true,$2,$2)`, trServiceID, t0)
	receipt := trReceiptID
	poll1, poll2, poll3 := t0.Add(time.Minute), t0.Add(6*time.Minute), t0.Add(20*time.Minute)
	pending := Delivery{ID: trServiceID, Status: "pending"}
	trMustSettle(t, p, pending, settleOutcome{status: "submitted", attempts: 1, last: &poll1, next: poll1.Add(time.Minute), receiptID: &receipt}, poll1)
	trExpectSubmitted(t, p, trServiceID, "submitted", poll1)
	submitted := Delivery{ID: trServiceID, Status: "submitted"}
	trMustSettle(t, p, submitted, settleOutcome{status: "submitted", attempts: 1, last: &poll1, next: poll2.Add(time.Minute)}, poll2)
	trExpectSubmitted(t, p, trServiceID, "submitted", poll1)
	trMustSettle(t, p, submitted, settleOutcome{status: "sent", attempts: 1, last: &poll3, next: poll3}, poll3)
	trExpectSubmitted(t, p, trServiceID, "sent", poll1)

	// A late poll that read the row as submitted and a duplicate terminal settlement both lose.
	trMustBeStale(t, p, submitted, settleOutcome{status: "uncertain", attempts: 1, last: &poll3, next: poll3}, poll3)
	trMustBeStale(t, p, Delivery{ID: trServiceID, Status: "sent"}, settleOutcome{status: "failed", attempts: 1, last: &poll3, next: poll3}, poll3)
	trExpectSubmitted(t, p, trServiceID, "sent", poll1)

	execute(t, p, `INSERT INTO notification_deliveries(id,channel,status,service_route,service_may_have_posted,service_receipt_id,submitted_at,created_at,next_attempt_at) VALUES($1,'telegram','submitted',true,true,$2,$3,$3,$3)`, trUncertainID, trReceipt2ID, t0)
	late := Delivery{ID: trUncertainID, Status: "submitted"}
	trMustSettle(t, p, late, settleOutcome{status: "uncertain", attempts: 1, next: poll3}, poll3)
	trMustBeStale(t, p, late, settleOutcome{status: "uncertain", attempts: 1, next: poll3}, poll3)
	trExpectSubmitted(t, p, trUncertainID, "uncertain", t0)
	if got := trTotal(t, p, "uncertain"); got != 1 {
		t.Fatalf("uncertain counter=%d", got)
	}
	worker := &Store{DB: p, Now: func() time.Time { return poll3.Add(48 * time.Hour) }}
	if ok, err := worker.Dispatch(ctx); ok || err != nil {
		t.Fatalf("terminal delivery redispatched: %t %v", ok, err)
	}
}

func TestAC3FailureCounterDurableAfterFailedRowDeleted(t *testing.T) {
	p, ctx := database(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	worker := trExpiryWorker(t, p, &now)
	trInsertExpired(t, p, trFirstFailID, now)
	trDispatchOnce(t, worker)
	trExpectFailures(t, p, 1, 1)
	execute(t, p, `DELETE FROM notification_deliveries WHERE id=$1`, trFirstFailID)
	trExpectFailures(t, p, 1, 0)
	now = now.Add(time.Minute)
	trInsertExpired(t, p, trSecondFailID, now)
	trDispatchOnce(t, worker)
	trExpectFailures(t, p, 2, 1)
	if ok, err := worker.Dispatch(ctx); ok || err != nil {
		t.Fatalf("failed delivery redispatched: %t %v", ok, err)
	}
}

// A genuine SQL error in the counter statement (bigint overflow, SQLSTATE 22003) still rolls
// back the settlement, and the delivery settles once the fault is cleared.
func TestAC3GenuineCounterSQLErrorRollsBackSettlementAndRecovers(t *testing.T) {
	p, ctx := database(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	worker := trExpiryWorker(t, p, &now)
	trInsertExpired(t, p, trFirstFailID, now)
	execute(t, p, `UPDATE notification_delivery_transitions SET total=9223372036854775807 WHERE outcome='failed'`)
	_, err := worker.Dispatch(ctx)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "22003" {
		t.Fatalf("counter overflow error=%v, want SQLSTATE 22003", err)
	}
	if got := trStatus(t, p, trFirstFailID); got != "pending" {
		t.Fatalf("settlement not rolled back: status=%s", got)
	}
	execute(t, p, `UPDATE notification_delivery_transitions SET total=0 WHERE outcome='failed'`)
	trDispatchOnce(t, worker)
	trExpectFailures(t, p, 1, 1)
}

// A missing seed row no longer blocks the terminal outcome; the transition is still counted.
func TestAC3MissingFailedCounterRowIsRecreatedAndCounted(t *testing.T) {
	p, ctx := database(t)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	worker := trExpiryWorker(t, p, &now)
	trInsertExpired(t, p, trFirstFailID, now)
	execute(t, p, `DELETE FROM notification_delivery_transitions WHERE outcome='failed'`)
	trDispatchOnce(t, worker)
	trExpectFailures(t, p, 1, 1)
	if ok, err := worker.Dispatch(ctx); ok || err != nil {
		t.Fatalf("failed delivery redispatched: %t %v", ok, err)
	}
}
