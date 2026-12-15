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
	pool, err := openCredentialResetDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	email := ownerEmail()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return errors.New("could not start the password reset")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	if email == "" {
		var users int
		if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(min(id::text), '') FROM users`).Scan(&users, &id); err != nil || users != 1 {
			return errors.New("set SPEEDTEST_OWNER_EMAIL: there is not exactly one account")
		}
	} else if err := tx.QueryRow(ctx, `SELECT id::text FROM users WHERE email=$1`, email).Scan(&id); err != nil {
		return errors.New("no account has that email address")
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2, updated_at=now() WHERE id=$1`, id, hash); err != nil {
		return errors.New("could not set the password")
	}
	if err := auth.ResetCredentialsTx(ctx, tx, id, "", "operator", ""); err != nil {
		return errors.New("could not reset account credentials")
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("could not save the new password")
	}
	_, _ = fmt.Fprintln(stdout, "owner password reset; all sessions were signed out and API access tokens were revoked")
	return nil
}

// runDisableTwoFactor removes the second factor, revokes API access tokens, and ends the account's sessions.
func runDisableTwoFactor(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: [SPEEDTEST_OWNER_EMAIL=you@example.com] center disable-2fa")
	}
	pool, err := openCredentialResetDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	email := ownerEmail()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return errors.New("could not start the two-factor reset")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	if email == "" {
		var users int
		if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(min(id::text), '') FROM users`).Scan(&users, &id); err != nil || users != 1 {
			return errors.New("set SPEEDTEST_OWNER_EMAIL: there is not exactly one account")
		}
	} else if err := tx.QueryRow(ctx, `SELECT id::text FROM users WHERE email=$1`, email).Scan(&id); err != nil {
		return errors.New("no account has that email address")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM user_two_factor WHERE user_id=$1`, id); err != nil {
		return errors.New("could not remove two-factor sign-in")
	}
	if err := auth.ResetCredentialsTx(ctx, tx, id, "", "operator", ""); err != nil {
		return errors.New("could not reset account credentials")
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("could not save the change")
	}
	_, _ = fmt.Fprintln(stdout, "two-factor sign-in removed; all sessions were signed out and API access tokens were revoked")
	return nil
}
