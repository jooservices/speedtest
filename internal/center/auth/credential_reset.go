package auth

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/audit"
)

// ResetCredentialsTx revokes a user's API tokens, ends all sessions except the one being rotated, and audits the counts.
func ResetCredentialsTx(ctx context.Context, tx pgx.Tx, userID, keepSessionHash, actor, remote string) error {
	// The account row is locked before any token is revoked or any session ended. Token creation takes the same
	// lock and only then re-reads the session, so it cannot insert in the gap after revocation and before commit.
	if err := lockResetAccount(ctx, tx, userID); err != nil {
		return err
	}
	revoked, err := tx.Exec(ctx, `UPDATE api_access_tokens SET revoked_at=now()
		WHERE user_id=$1 AND revoked_at IS NULL`, userID)
	if err != nil {
		return err
	}
	ended, err := tx.Exec(ctx, `DELETE FROM sessions
		WHERE user_id=$1 AND ($2='' OR token_hash<>$2)`, userID, keepSessionHash)
	if err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		Actor: actor, Action: "auth.credentials_reset", TargetType: "user", TargetID: userID, Remote: remote,
		Summary: fmt.Sprintf("Credential reset ended sessions=%d and revoked API access tokens=%d", ended.RowsAffected(), revoked.RowsAffected()),
	})
}

func lockResetAccount(ctx context.Context, tx pgx.Tx, userID string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id::text FROM users WHERE id=$1 FOR UPDATE`, userID).Scan(&id)
}
