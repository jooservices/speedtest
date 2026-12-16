package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/auth"
)

type credentialResetDB interface {
	Begin(context.Context) (pgx.Tx, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	Close()
}

var openCredentialResetDB = func(ctx context.Context) (credentialResetDB, error) {
	pool, _, err := openCenterDatabase(ctx, nil)
	return pool, err
}

// accountID resolves the account the operator means: SPEEDTEST_OWNER_EMAIL, or the only account when it is
// unset. Both credential-reset commands need it, and having it once keeps each of them inside the project's
// complexity limit as well as stating the rule in one place.
func accountID(ctx context.Context, tx pgx.Tx, email string) (string, error) {
	var id string
	if email == "" {
		var users int
		if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(min(id::text), '') FROM users`).Scan(&users, &id); err != nil || users != 1 {
			return "", errors.New("set SPEEDTEST_OWNER_EMAIL: there is not exactly one account")
		}
		return id, nil
	}
	if err := tx.QueryRow(ctx, `SELECT id::text FROM users WHERE email=$1`, email).Scan(&id); err != nil {
		return "", errors.New("no account has that email address")
	}
	return id, nil
}

// withCredentialReset opens the database, resolves the account, runs change inside one transaction, resets the
// account's credentials and commits. Nothing is committed when change fails, so a command cannot leave an
// account with a new secret and its old tokens still valid.
func withCredentialReset(ctx context.Context, startError, saveError string, change func(pgx.Tx, string) error) error {
	pool, err := openCredentialResetDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return errors.New(startError)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, err := accountID(ctx, tx, ownerEmail())
	if err != nil {
		return err
	}
	if err := change(tx, id); err != nil {
		return err
	}
	if err := auth.ResetCredentialsTx(ctx, tx, id, "", "operator", ""); err != nil {
		return errors.New("could not reset account credentials")
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New(saveError)
	}
	return nil
}

// runResetOwnerPassword sets a new password, revokes API access tokens, and ends the account's sessions.
// The account is SPEEDTEST_OWNER_EMAIL, or the only account when unset.
func runResetOwnerPassword(ctx context.Context, args []string, input io.Reader, stdout io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: [SPEEDTEST_OWNER_EMAIL=you@example.com] center reset-owner-password < password-file")
	}
	hash, err := readNewPassword(input)
	if err != nil {
		return err
	}
	err = withCredentialReset(ctx, "could not start the password reset", "could not save the new password", func(tx pgx.Tx, id string) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2, updated_at=now() WHERE id=$1`, id, hash); err != nil {
			return errors.New("could not set the password")
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "owner password reset; all sessions were signed out and API access tokens were revoked")
	return nil
}

// runDisableTwoFactor removes the second factor, revokes API access tokens, and ends the account's sessions.
func runDisableTwoFactor(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: [SPEEDTEST_OWNER_EMAIL=you@example.com] center disable-2fa")
	}
	err := withCredentialReset(ctx, "could not start the two-factor reset", "could not save the change", func(tx pgx.Tx, id string) error {
		if _, err := tx.Exec(ctx, `DELETE FROM user_two_factor WHERE user_id=$1`, id); err != nil {
			return errors.New("could not remove two-factor sign-in")
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "two-factor sign-in removed; all sessions were signed out and API access tokens were revoked")
	return nil
}
