package notify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type execFailTx struct {
	pgx.Tx
	calls, failAt int
	err           error
}

func (f *execFailTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	f.calls++
	if f.calls == f.failAt {
		return pgconn.CommandTag{}, f.err
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func TestAC3PersistSettlementPropagatesExecErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
	}{{"settle update", 1}, {"transition increment", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := errors.New("exec failed")
			tx := &execFailTx{failAt: tc.failAt, err: sentinel}
			err := persistSettlement(context.Background(), tx, Delivery{Status: "pending"}, settleOutcome{status: "failed"}, 0, time.Now())
			if !errors.Is(err, sentinel) {
				t.Fatalf("err = %v, want %v", err, sentinel)
			}
			if tx.calls != tc.failAt {
				t.Fatalf("Exec calls = %d, want %d", tx.calls, tc.failAt)
			}
		})
	}
}
