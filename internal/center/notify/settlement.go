package notify

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrStaleSettlement reports that the claimed row is not pending or submitted, or no longer has
// the status the worker read. Nothing is persisted; the caller rolls back.
var ErrStaleSettlement = errors.New("delivery settlement is stale")

// errTransitionUnseeded reports a missing notification_delivery_transitions row (migration 00043).
var errTransitionUnseeded = errors.New("delivery transition counter is not seeded")

const (
	// settleUpdateSQL only matches the status read under FOR UPDATE ($10). submitted_at keeps
	// the first observed submission and survives later polls and terminal states.
	settleUpdateSQL = `
UPDATE notification_deliveries
SET status = $2,
    attempts = $3,
    last_attempt = $4,
    error = $5,
    next_attempt_at = $6,
    service_receipt_id = COALESCE($7::uuid, service_receipt_id),
    service_text = CASE WHEN $2 IN ('submitted', 'sent', 'failed', 'uncertain') THEN NULL ELSE service_text END,
    service_failure_streak = $8,
    submitted_at = CASE WHEN $2 = 'submitted' THEN COALESCE(submitted_at, $9) ELSE submitted_at END
WHERE id = $1
  AND status = $10`

	// transitionIncrementSQL bumps a durable counter that is independent of surviving rows.
	transitionIncrementSQL = `
UPDATE notification_delivery_transitions
SET total = total + 1
WHERE outcome = $1`
)

// persistSettlement records o on the claimed pending or submitted row and, when it moves into
// failed or uncertain, increments the matching transition counter in the same transaction.
func persistSettlement(ctx context.Context, tx pgx.Tx, d Delivery, o settleOutcome, streak int, now time.Time) error {
	if d.Status != "pending" && d.Status != "submitted" {
		return ErrStaleSettlement
	}
	tag, err := tx.Exec(ctx, settleUpdateSQL, d.ID, o.status, o.attempts, o.last, o.safeError, o.next, o.receiptID, streak, now, d.Status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStaleSettlement
	}
	if o.status != "failed" && o.status != "uncertain" {
		return nil
	}
	tag, err = tx.Exec(ctx, transitionIncrementSQL, o.status)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errTransitionUnseeded
	}
	return nil
}
