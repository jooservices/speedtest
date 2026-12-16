package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type resetCommandScan struct {
	values []any
	err    error
}

func resetCommandLookupRow(query string, users int, queryErr error) pgx.Row {
	if queryErr != nil {
		return resetCommandScan{err: queryErr}
	}
	if strings.Contains(query, "count(*)") {
		return resetCommandScan{values: []any{users, "owner-id"}}
	}
	return resetCommandScan{values: []any{"owner-id"}}
}

func (row resetCommandScan) Scan(destinations ...any) error {
	if row.err != nil {
		return row.err
	}
	if len(destinations) != len(row.values) {
		return errors.New("reset command scan count mismatch")
	}
	for index, destination := range destinations {
		switch target := destination.(type) {
		case *int:
			*target = row.values[index].(int)
		case *string:
			*target = row.values[index].(string)
		default:
			return errors.New("unsupported reset command scan target")
		}
	}
	return nil
}

type resetCommandDBStub struct {
	tx       *resetCommandTxStub
	beginErr error
	queryErr error
	users    int
	closed   bool
}

func (db *resetCommandDBStub) Begin(context.Context) (pgx.Tx, error) {
	if db.beginErr != nil {
		return nil, db.beginErr
	}
	return db.tx, nil
}

func (db *resetCommandDBStub) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	return resetCommandLookupRow(query, db.users, db.queryErr)
}

func (db *resetCommandDBStub) Close() { db.closed = true }

type resetCommandTxStub struct {
	pgx.Tx
	calls       []string
	failExecAt  int
	queryErr    error
	users       int
	commitErr   error
	commitCalls int
}

func (tx *resetCommandTxStub) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	return resetCommandLookupRow(query, tx.users, tx.queryErr)
}

func (tx *resetCommandTxStub) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	tx.calls = append(tx.calls, query)
	if len(tx.calls) == tx.failExecAt {
		return pgconn.CommandTag{}, errors.New("exec failed")
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (tx *resetCommandTxStub) Commit(context.Context) error {
	tx.commitCalls++
	return tx.commitErr
}

func (*resetCommandTxStub) Rollback(context.Context) error { return nil }

func installResetCommandDB(t *testing.T, db *resetCommandDBStub, openErr error) {
	t.Helper()
	previous := openCredentialResetDB
	openCredentialResetDB = func(context.Context) (credentialResetDB, error) { return db, openErr }
	t.Cleanup(func() { openCredentialResetDB = previous })
}

func TestRunResetOwnerPasswordCommandTransactions(t *testing.T) {
	failure := errors.New("database failure")
	tests := []struct {
		name      string
		args      []string
		password  string
		email     string
		openErr   error
		beginErr  error
		queryErr  error
		users     int
		failExec  int
		commitErr error
		wantError bool
	}{
		{name: "arguments", args: []string{"unexpected"}, wantError: true},
		{name: "invalid password", password: "short\n", wantError: true},
		{name: "open error", password: "a valid reset password 41\n", openErr: failure, wantError: true},
		{name: "begin error", password: "a valid reset password 41\n", beginErr: failure, wantError: true},
		{name: "account count error", password: "a valid reset password 41\n", users: 1, queryErr: failure, wantError: true},
		{name: "no sole account", password: "a valid reset password 41\n", users: 0, wantError: true},
		{name: "account lookup error", password: "a valid reset password 41\n", email: "owner@example.com", queryErr: failure, wantError: true},
		{name: "password update error", password: "a valid reset password 41\n", email: "owner@example.com", failExec: 1, wantError: true},
		{name: "credential reset error", password: "a valid reset password 41\n", email: "owner@example.com", failExec: 2, wantError: true},
		{name: "commit error", password: "a valid reset password 41\n", email: "owner@example.com", commitErr: failure, wantError: true},
		{name: "success without configured email", password: "a valid reset password 41\n", users: 1},
		{name: "success with configured email", password: "a valid reset password 41\n", email: "owner@example.com"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SPEEDTEST_OWNER_EMAIL", test.email)
			tx := &resetCommandTxStub{failExecAt: test.failExec, queryErr: test.queryErr, users: test.users, commitErr: test.commitErr}
			db := &resetCommandDBStub{tx: tx, beginErr: test.beginErr, queryErr: test.queryErr, users: test.users}
			installResetCommandDB(t, db, test.openErr)
			err := runResetOwnerPassword(context.Background(), test.args, strings.NewReader(test.password), io.Discard)
			assertResetOwnerPasswordResult(t, test.openErr, test.args, test.password, test.wantError, err, db, tx)
		})
	}
}

func assertResetOwnerPasswordResult(t *testing.T, openErr error, args []string, password string, wantError bool, err error, db *resetCommandDBStub, tx *resetCommandTxStub) {
	t.Helper()
	if (err != nil) != wantError {
		t.Fatalf("runResetOwnerPassword() error = %v, want error=%t", err, wantError)
	}
	if openErr == nil && len(args) == 0 && password != "short\n" && !db.closed {
		t.Fatal("database was not closed")
	}
	if !wantError {
		assertResetOwnerPasswordCalls(t, tx)
	}
}

func assertResetOwnerPasswordCalls(t *testing.T, tx *resetCommandTxStub) {
	t.Helper()
	if len(tx.calls) != 4 || tx.commitCalls != 1 ||
		!strings.Contains(tx.calls[1], "UPDATE api_access_tokens") ||
		!strings.Contains(tx.calls[2], "DELETE FROM sessions") ||
		!strings.Contains(tx.calls[3], "INSERT INTO audit_log") {
		t.Fatalf("reset transaction calls=%q commits=%d", tx.calls, tx.commitCalls)
	}
}

func TestRunDisableTwoFactorCommandTransactions(t *testing.T) {
	failure := errors.New("database failure")
	tests := []struct {
		name      string
		args      []string
		email     string
		openErr   error
		beginErr  error
		queryErr  error
		users     int
		failExec  int
		commitErr error
		wantError bool
	}{
		{name: "arguments", args: []string{"unexpected"}, wantError: true},
		{name: "open error", openErr: failure, wantError: true},
		{name: "begin error", beginErr: failure, wantError: true},
		{name: "account count error", users: 1, queryErr: failure, wantError: true},
		{name: "no sole account", users: 0, wantError: true},
		{name: "account lookup error", email: "owner@example.com", queryErr: failure, wantError: true},
		{name: "two-factor delete error", email: "owner@example.com", failExec: 1, wantError: true},
		{name: "credential reset error", email: "owner@example.com", failExec: 2, wantError: true},
		{name: "commit error", email: "owner@example.com", commitErr: failure, wantError: true},
		{name: "success without configured email", users: 1},
		{name: "success with configured email", email: "owner@example.com"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("SPEEDTEST_OWNER_EMAIL", test.email)
			tx := &resetCommandTxStub{failExecAt: test.failExec, queryErr: test.queryErr, users: test.users, commitErr: test.commitErr}
			db := &resetCommandDBStub{tx: tx, beginErr: test.beginErr, queryErr: test.queryErr, users: test.users}
			installResetCommandDB(t, db, test.openErr)
			err := runDisableTwoFactor(context.Background(), test.args, io.Discard)
			assertDisableTwoFactorResult(t, test.openErr, test.args, test.wantError, err, db, tx)
		})
	}
}

func assertDisableTwoFactorResult(t *testing.T, openErr error, args []string, wantError bool, err error, db *resetCommandDBStub, tx *resetCommandTxStub) {
	t.Helper()
	if (err != nil) != wantError {
		t.Fatalf("runDisableTwoFactor() error = %v, want error=%t", err, wantError)
	}
	if openErr == nil && len(args) == 0 && !db.closed {
		t.Fatal("database was not closed")
	}
	if !wantError {
		assertDisableTwoFactorCalls(t, tx)
	}
}

func assertDisableTwoFactorCalls(t *testing.T, tx *resetCommandTxStub) {
	t.Helper()
	if len(tx.calls) != 4 || tx.commitCalls != 1 ||
		!strings.Contains(tx.calls[0], "DELETE FROM user_two_factor") ||
		!strings.Contains(tx.calls[1], "UPDATE api_access_tokens") ||
		!strings.Contains(tx.calls[2], "DELETE FROM sessions") ||
		!strings.Contains(tx.calls[3], "INSERT INTO audit_log") {
		t.Fatalf("two-factor reset transaction calls=%q commits=%d", tx.calls, tx.commitCalls)
	}
}

func TestCredentialResetDatabaseOpenerRejectsInvalidConfigurationWithoutConnecting(t *testing.T) {
	t.Setenv("SPEEDTEST_DB_PORT", "not-a-port")
	if _, err := openCredentialResetDB(context.Background()); err == nil {
		t.Fatal("credential reset database opener accepted an invalid database port")
	}
}
