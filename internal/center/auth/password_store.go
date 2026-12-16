package auth

import (
	"context"
	"time"
)

// ChangePassword updates the password and resets credentials in one transaction, then rotates the caller's session.
func (s *PostgresStore) ChangePassword(ctx context.Context, userID, actor, remote, oldPasswordHash, newPasswordHash, oldSessionHash, newSessionHash, newCSRFHash string, expires time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	updated, err := tx.Exec(ctx, `UPDATE users SET password_hash=$1,updated_at=now()
		WHERE id=$2 AND password_hash=$3`, newPasswordHash, userID, oldPasswordHash)
	if err != nil {
		return err
	}
	if updated.RowsAffected() != 1 {
		return ErrInvalidCurrentPass
	}
	if err := ResetCredentialsTx(ctx, tx, userID, oldSessionHash, actor, remote); err != nil {
		return err
	}
	rotated, err := tx.Exec(ctx, `UPDATE sessions
		SET token_hash=$1,csrf_token_hash=$2,created_at=now(),expires_at=$3
		WHERE token_hash=$4 AND user_id=$5 AND expires_at>now()`, newSessionHash, newCSRFHash, expires, oldSessionHash, userID)
	if err != nil {
		return err
	}
	if rotated.RowsAffected() != 1 {
		return ErrInvalidSession
	}
	return tx.Commit(ctx)
}
