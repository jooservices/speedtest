package schedules

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// LockBudgetEvaluation takes the transaction-scoped advisory lock that serializes budget and schedule
// policy changes, global schedule revision bumps and first engine adoption. Callers take it before any
// row lock to keep a stable lock order (advisory lock, node row, schedule rows).
func LockBudgetEvaluation(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('speedtest:usage-budget-evaluation'))`)
	return err
}
