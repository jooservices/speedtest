package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type storeExecOutcome struct {
	rows int64
	err  error
}

type storeTestPool struct {
	queryRows   []storeTestRow // answered in order before queryValues is used
	queryValues []any
	queryErr    error
	exec        []storeExecOutcome
	beginErr    error
	tx          *storeTestTx
}

func (p *storeTestPool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return runStoreExec(&p.exec)
}

func (p *storeTestPool) QueryRow(context.Context, string, ...any) pgx.Row {
	if len(p.queryRows) > 0 {
		row := p.queryRows[0]
		p.queryRows = p.queryRows[1:]
		return row
	}
	return storeTestRow{values: p.queryValues, err: p.queryErr}
}

func (p *storeTestPool) Begin(context.Context) (pgx.Tx, error) {
	if p.beginErr != nil {
		return nil, p.beginErr
	}
	if p.tx == nil {
		p.tx = &storeTestTx{}
	}
	return p.tx, nil
}

type storeTestTx struct {
	pgx.Tx
	exec      []storeExecOutcome
	execFunc  func(string, ...any) (pgconn.CommandTag, error)
	calls     []storeTestExecCall
	commitErr error
}

type storeTestExecCall struct {
	query string
	args  []any
}

func (tx *storeTestTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	tx.calls = append(tx.calls, storeTestExecCall{query: query, args: append([]any(nil), args...)})
	if tx.execFunc != nil {
		return tx.execFunc(query, args...)
	}
	return runStoreExec(&tx.exec)
}

func (tx *storeTestTx) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	if len(args) == 0 {
		return storeTestRow{err: errors.New("missing query argument")}
	}
	return storeTestRow{values: []any{fmt.Sprint(args[0])}}
}

func (tx *storeTestTx) Commit(context.Context) error   { return tx.commitErr }
func (tx *storeTestTx) Rollback(context.Context) error { return nil }

func runStoreExec(outcomes *[]storeExecOutcome) (pgconn.CommandTag, error) {
	if len(*outcomes) == 0 {
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
	outcome := (*outcomes)[0]
	*outcomes = (*outcomes)[1:]
	if outcome.err != nil {
		return pgconn.CommandTag{}, outcome.err
	}
	return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", outcome.rows)), nil
}

type storeTestRow struct {
	values []any
	err    error
}

func (row storeTestRow) Scan(destinations ...any) error {
	if row.err != nil {
		return row.err
	}
	if len(destinations) != len(row.values) {
		return fmt.Errorf("got %d destinations for %d values", len(destinations), len(row.values))
	}
	for index, destination := range destinations {
		pointer := reflect.ValueOf(destination)
		if pointer.Kind() != reflect.Pointer || !pointer.Elem().CanSet() {
			return fmt.Errorf("destination %d is not a settable pointer", index)
		}
		value := reflect.ValueOf(row.values[index])
		if !value.IsValid() {
			pointer.Elem().Set(reflect.Zero(pointer.Elem().Type()))
			continue
		}
		if !value.Type().AssignableTo(pointer.Elem().Type()) {
			return fmt.Errorf("value %d has type %s, destination has type %s", index, value.Type(), pointer.Elem().Type())
		}
		pointer.Elem().Set(value)
	}
	return nil
}

func TestPostgresStoreCreateAndReadSessionResults(t *testing.T) {
	failure := errors.New("query failed")
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{err: failure}}}}).CreateSession(context.Background(), "token", nil, "csrf", time.Now().Add(time.Hour)); !errors.Is(err, failure) {
		t.Fatalf("CreateSession cleanup error = %v", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{rows: 0}, {err: failure}}}}).CreateSession(context.Background(), "token", nil, "csrf", time.Now().Add(time.Hour)); !errors.Is(err, failure) {
		t.Fatalf("CreateSession insert error = %v", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{}}).CreateSession(context.Background(), "token", nil, "csrf", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession success error = %v", err)
	}

	store := func(values []any, err error) *PostgresStore {
		return &PostgresStore{pool: &storeTestPool{queryValues: values, queryErr: err}}
	}
	if _, err := store(nil, pgx.ErrNoRows).GetSession(context.Background(), "token", time.Now()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("GetSession missing error = %v", err)
	}
	if _, err := store(nil, failure).GetSession(context.Background(), "token", time.Now()); !errors.Is(err, failure) {
		t.Fatalf("GetSession query error = %v", err)
	}
	expires := time.Now().Add(time.Hour)
	anonymous, err := store([]any{"csrf-hash", expires, pgtype.Text{}, pgtype.Text{}, pgtype.Text{}}, nil).GetSession(context.Background(), "token", time.Now())
	if err != nil || anonymous.Identity != nil || anonymous.CSRFTokenHash != "csrf-hash" {
		t.Fatalf("GetSession anonymous result = %+v, %v", anonymous, err)
	}
	owner, err := store([]any{"csrf-hash", expires, pgtype.Text{String: "owner-id", Valid: true}, pgtype.Text{String: "owner@example.com", Valid: true}, pgtype.Text{String: RoleViewer, Valid: true}}, nil).GetSession(context.Background(), "token", time.Now())
	if err != nil || owner.Identity == nil || owner.Identity.ID != "owner-id" || owner.Identity.Email != "owner@example.com" || owner.Identity.Role != RoleViewer {
		t.Fatalf("GetSession owner result = %+v, %v", owner, err)
	}
}

func TestPostgresStoreFindAndDeleteResults(t *testing.T) {
	failure := errors.New("query failed")
	storeForRow := func(values []any, err error) *PostgresStore {
		return &PostgresStore{pool: &storeTestPool{queryValues: values, queryErr: err}}
	}
	if _, err := storeForRow(nil, pgx.ErrNoRows).FindUserByEmail(context.Background(), "missing@example.test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindUser missing email error = %v", err)
	}
	if _, err := storeForRow(nil, failure).FindUserByID(context.Background(), "owner-id"); !errors.Is(err, failure) {
		t.Fatalf("FindUser query error = %v", err)
	}
	credential, err := storeForRow([]any{"owner-id", "owner@example.com", "argon2id-hash", RoleOwner}, nil).FindUserByEmail(context.Background(), "owner@example.com")
	if err != nil || credential.ID != "owner-id" || credential.Email != "owner@example.com" || credential.PasswordHash != "argon2id-hash" || credential.Role != RoleOwner {
		t.Fatalf("FindUser result = %+v, %v", credential, err)
	}

	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{err: failure}}}}).DeleteSession(context.Background(), "token"); !errors.Is(err, failure) {
		t.Fatalf("DeleteSession query error = %v", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{rows: 0}}}}).DeleteSession(context.Background(), "token"); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("DeleteSession missing error = %v", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{rows: 1}}}}).DeleteSession(context.Background(), "token"); err != nil {
		t.Fatalf("DeleteSession success error = %v", err)
	}
}

func TestPostgresStoreRotationTransactionOutcomes(t *testing.T) {
	failure := errors.New("query failed")
	tests := []struct {
		name       string
		pool       *storeTestPool
		want       error
		wantCommit bool
	}{
		{name: "begin error", pool: &storeTestPool{beginErr: failure}, want: failure},
		{name: "delete error", pool: &storeTestPool{tx: &storeTestTx{exec: []storeExecOutcome{{err: failure}}}}, want: failure},
		{name: "stale anonymous session", pool: &storeTestPool{tx: &storeTestTx{exec: []storeExecOutcome{{rows: 0}}}}, want: ErrInvalidSession},
		{name: "insert error", pool: &storeTestPool{tx: &storeTestTx{exec: []storeExecOutcome{{rows: 1}, {err: failure}}}}, want: failure},
		{name: "commit error", pool: &storeTestPool{tx: &storeTestTx{exec: []storeExecOutcome{{rows: 1}, {rows: 1}}, commitErr: failure}}, want: failure, wantCommit: true},
		{name: "success", pool: &storeTestPool{tx: &storeTestTx{exec: []storeExecOutcome{{rows: 1}, {rows: 1}}}}, wantCommit: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := (&PostgresStore{pool: test.pool}).RotateAnonymousSession(context.Background(), "old", "owner-id", "new", "csrf", time.Now().Add(time.Hour))
			if !errors.Is(err, test.want) {
				t.Fatalf("RotateAnonymousSession() error = %v, want %v", err, test.want)
			}
			if test.wantCommit && test.pool.tx.commitErr == nil && err != nil {
				t.Fatalf("successful transaction returned %v", err)
			}
		})
	}
}

func TestPostgresStorePasswordTransactionOutcomes(t *testing.T) {
	failure := errors.New("query failed")
	base := func(exec []storeExecOutcome, beginErr, commitErr error) *storeTestPool {
		return &storeTestPool{beginErr: beginErr, tx: &storeTestTx{exec: exec, commitErr: commitErr}}
	}
	tests := []struct {
		name      string
		pool      *storeTestPool
		want      error
		wantError bool
	}{
		{name: "begin error", pool: base(nil, failure, nil), want: failure, wantError: true},
		{name: "update error", pool: base([]storeExecOutcome{{err: failure}}, nil, nil), want: failure, wantError: true},
		{name: "stale password hash", pool: base([]storeExecOutcome{{rows: 0}}, nil, nil), want: ErrInvalidCurrentPass, wantError: true},
		{name: "token revocation error", pool: base([]storeExecOutcome{{rows: 1}, {err: failure}}, nil, nil), want: failure, wantError: true},
		{name: "session deletion error", pool: base([]storeExecOutcome{{rows: 1}, {rows: 1}, {err: failure}}, nil, nil), want: failure, wantError: true},
		{name: "audit error", pool: base([]storeExecOutcome{{rows: 1}, {rows: 1}, {rows: 1}, {err: failure}}, nil, nil), want: failure, wantError: true},
		{name: "session rotation error", pool: base([]storeExecOutcome{{rows: 1}, {rows: 1}, {rows: 1}, {rows: 1}, {err: failure}}, nil, nil), want: failure, wantError: true},
		{name: "stale session", pool: base([]storeExecOutcome{{rows: 1}, {rows: 1}, {rows: 1}, {rows: 1}, {rows: 0}}, nil, nil), want: ErrInvalidSession, wantError: true},
		{name: "commit error", pool: base([]storeExecOutcome{{rows: 1}, {rows: 1}, {rows: 1}, {rows: 1}, {rows: 1}}, nil, failure), want: failure, wantError: true},
		{name: "success", pool: base([]storeExecOutcome{{rows: 1}, {rows: 1}, {rows: 1}, {rows: 1}, {rows: 1}}, nil, nil)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := (&PostgresStore{pool: test.pool}).ChangePassword(context.Background(), "owner-id", "owner@example.com", "", "old", "new", "old-session", "new-session", "csrf", time.Now().Add(time.Hour))
			if test.wantError && !errors.Is(err, test.want) {
				t.Fatalf("ChangePassword() error = %v, want %v", err, test.want)
			}
			if !test.wantError && err != nil {
				t.Fatalf("ChangePassword() error = %v", err)
			}
		})
	}
}

type queryCommandTag struct {
	match string
	tag   string
}

// commandTagForQuery maps a statement to its command tag. overrides are searched before the
// default credential statements, so a test lists only a tag that differs. Any other statement fails the test.
func commandTagForQuery(t *testing.T, query string, overrides []queryCommandTag) (pgconn.CommandTag, error) {
	t.Helper()
	for _, row := range append(overrides, credentialChangeTags()...) {
		if strings.Contains(query, row.match) {
			return pgconn.NewCommandTag(row.tag), nil
		}
	}
	t.Fatalf("unexpected transaction statement: %q", query)
	return pgconn.CommandTag{}, errors.New("unexpected transaction statement")
}

func credentialChangeTags() []queryCommandTag {
	return []queryCommandTag{
		{match: "UPDATE users", tag: "UPDATE 1"},
		{match: "UPDATE api_access_tokens", tag: "UPDATE 3"},
		{match: "DELETE FROM sessions", tag: "DELETE 2"},
		{match: "INSERT INTO audit_log", tag: "INSERT 1"},
		{match: "UPDATE sessions", tag: "UPDATE 1"},
	}
}

func TestResetCredentialsTxErrorAndSuccessOutcomes(t *testing.T) {
	failure := errors.New("query failed")
	tests := []struct {
		name string
		exec []storeExecOutcome
		want error
	}{
		{name: "token revocation error", exec: []storeExecOutcome{{err: failure}}, want: failure},
		{name: "session deletion error", exec: []storeExecOutcome{{rows: 2}, {err: failure}}, want: failure},
		{name: "audit error", exec: []storeExecOutcome{{rows: 3}, {rows: 2}, {err: failure}}, want: failure},
		{name: "success", exec: []storeExecOutcome{{rows: 3}, {rows: 2}, {rows: 1}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tx := &storeTestTx{exec: test.exec}
			err := ResetCredentialsTx(context.Background(), tx, "owner-id", "rotating-session-hash", "owner@example.com", "192.0.2.9")
			if !errors.Is(err, test.want) {
				t.Fatalf("ResetCredentialsTx() error = %v, want %v", err, test.want)
			}
			if test.want != nil {
				return
			}
			assertResetCredentialsSuccess(t, tx)
		})
	}
}

func assertResetCredentialsSuccess(t *testing.T, tx *storeTestTx) {
	t.Helper()
	if len(tx.calls) != 3 || !strings.Contains(tx.calls[0].query, "UPDATE api_access_tokens SET revoked_at=now()") ||
		!strings.Contains(tx.calls[1].query, "DELETE FROM sessions") || tx.calls[1].args[1] != "rotating-session-hash" {
		t.Fatalf("credential reset statements = %+v", tx.calls)
	}
	assertResetCredentialsAudit(t, tx.calls[2])
}

func assertResetCredentialsAudit(t *testing.T, audit storeTestExecCall) {
	t.Helper()
	if !strings.Contains(audit.query, "INSERT INTO audit_log") || !strings.Contains(fmt.Sprint(audit.args), "sessions=2") ||
		!strings.Contains(fmt.Sprint(audit.args), "tokens=3") || strings.Contains(fmt.Sprint(audit.args), "rotating-session-hash") {
		t.Fatalf("credential reset audit = %+v", audit)
	}
	if audit.args[7] != "192.0.2.9" {
		t.Fatalf("credential reset audit remote = %v, want 192.0.2.9", audit.args[7])
	}
}

func TestPostgresStoreChangePasswordRevokesTokensAndAuditsCredentialCounts(t *testing.T) {
	tx := &storeTestTx{execFunc: func(query string, _ ...any) (pgconn.CommandTag, error) {
		return commandTagForQuery(t, query, nil)
	}}
	err := (&PostgresStore{pool: &storeTestPool{tx: tx}}).ChangePassword(context.Background(), "owner-id", "owner@example.com", "192.0.2.9", "old", "new",
		"old-session-hash", "rotated-session-hash", "csrf-hash", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("ChangePassword() error = %v", err)
	}
	assertChangePasswordRevocation(t, tx)
}

func assertChangePasswordRevocation(t *testing.T, tx *storeTestTx) {
	t.Helper()
	if len(tx.calls) != 5 {
		t.Fatalf("ChangePassword() executed %d statements, want 5", len(tx.calls))
	}
	assertChangePasswordTokenStatement(t, tx.calls[1])
	assertChangePasswordSessionStatement(t, tx.calls[2])
	assertChangePasswordAuditStatement(t, tx.calls[3])
}

func assertChangePasswordTokenStatement(t *testing.T, call storeTestExecCall) {
	t.Helper()
	if !strings.Contains(call.query, "UPDATE api_access_tokens SET revoked_at=now()") ||
		!strings.Contains(call.query, "user_id=$1") || len(call.args) != 1 || call.args[0] != "owner-id" {
		t.Fatalf("credential reset token statement = %+v", call)
	}
}

func assertChangePasswordSessionStatement(t *testing.T, call storeTestExecCall) {
	t.Helper()
	if !strings.Contains(call.query, "DELETE FROM sessions") ||
		!strings.Contains(call.query, "user_id=$1") || len(call.args) != 2 ||
		call.args[0] != "owner-id" || call.args[1] != "old-session-hash" {
		t.Fatalf("credential reset session statement = %+v", call)
	}
}

func assertChangePasswordAuditStatement(t *testing.T, audit storeTestExecCall) {
	t.Helper()
	if !strings.Contains(audit.query, "INSERT INTO audit_log") || len(audit.args) != 10 {
		t.Fatalf("credential reset audit statement = %+v", audit)
	}
	assertChangePasswordAuditOmitsSecrets(t, audit.args)
	if !strings.Contains(fmt.Sprint(audit.args), "sessions=2") || !strings.Contains(fmt.Sprint(audit.args), "tokens=3") {
		t.Fatalf("credential reset audit does not report ended counts: %+v", audit.args)
	}
}

func assertChangePasswordAuditOmitsSecrets(t *testing.T, args []any) {
	t.Helper()
	for _, value := range args {
		if strings.Contains(fmt.Sprint(value), "old-session-hash") || strings.Contains(fmt.Sprint(value), "rotated-session-hash") || strings.Contains(fmt.Sprint(value), "csrf-hash") {
			t.Fatalf("credential reset audit contains a session secret: %+v", args)
		}
	}
}

func TestPostgresStoreSeedAdminReportsRandomAndDatabaseFailures(t *testing.T) {
	original := rand.Reader
	defer func() { rand.Reader = original }()
	store := &PostgresStore{pool: &storeTestPool{}}
	rand.Reader = failingRandomReader{}
	if err := store.SeedAdmin(context.Background(), DefaultAdminEmail, "hash"); err == nil {
		t.Fatal("SeedAdmin accepted an unavailable random source")
	}
	rand.Reader = original
	failure := errors.New("insert failed")
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{err: failure}}}}).SeedAdmin(context.Background(), DefaultAdminEmail, "hash"); !errors.Is(err, failure) {
		t.Fatalf("SeedAdmin insert error = %v", err)
	}
	if err := (&PostgresStore{pool: &storeTestPool{exec: []storeExecOutcome{{rows: 1}}}}).SeedAdmin(context.Background(), DefaultAdminEmail, "hash"); err != nil {
		t.Fatalf("SeedAdmin success error = %v", err)
	}
}
