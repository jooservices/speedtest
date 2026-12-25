package apitoken

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type fakeDB struct {
	row     func(string, ...any) pgx.Row
	rows    func(string, ...any) (pgx.Rows, error)
	exec    func(string, ...any) (pgconn.CommandTag, error)
	queries int
	begins  int
	txOpts  *pgx.TxOptions
	tx      *fakeTx
}

func (db *fakeDB) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	db.queries++
	return db.row(query, args...)
}
func (db *fakeDB) Query(_ context.Context, query string, args ...any) (pgx.Rows, error) {
	db.queries++
	return db.rows(query, args...)
}
func (db *fakeDB) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	db.queries++
	return db.exec(query, args...)
}
func (db *fakeDB) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	db.begins++
	db.txOpts = &opts
	db.tx = &fakeTx{db: db}
	return db.tx, nil
}

type fakeTx struct {
	pgx.Tx
	db        *fakeDB
	committed bool
}

func (tx *fakeTx) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return tx.db.QueryRow(ctx, query, args...)
}
func (tx *fakeTx) Commit(context.Context) error {
	tx.committed = true
	return nil
}
func (tx *fakeTx) Rollback(context.Context) error { return nil }

func committed(db *fakeDB) bool {
	return db.tx != nil && db.tx.committed
}

type scanRow func(...any) error

func (row scanRow) Scan(dest ...any) error { return row(dest...) }

type fakeRows struct {
	rows   [][]any
	index  int
	closed bool
	err    error
}

func (rows *fakeRows) Close()                                       { rows.closed = true }
func (rows *fakeRows) Err() error                                   { return rows.err }
func (rows *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT 0") }
func (rows *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (rows *fakeRows) Next() bool {
	if rows.index >= len(rows.rows) {
		rows.closed = true
		return false
	}
	rows.index++
	return true
}
func (rows *fakeRows) Scan(dest ...any) error {
	values := rows.rows[rows.index-1]
	if len(dest) != len(values) {
		return errors.New("scan destination count mismatch")
	}
	for i, value := range values {
		if err := assignScan(dest[i], value); err != nil {
			return err
		}
	}
	return nil
}
func (*fakeRows) Values() ([]any, error) { return nil, nil }
func (*fakeRows) RawValues() [][]byte    { return nil }
func (*fakeRows) Conn() *pgx.Conn        { return nil }
func (*fakeRows) TypeMap() *pgtype.Map   { return nil }

func assignScan(destination, source any) error {
	value := reflect.ValueOf(destination)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return errors.New("scan destination must be a non-nil pointer")
	}
	value = value.Elem()
	if source == nil {
		value.Set(reflect.Zero(value.Type()))
		return nil
	}
	sourceValue := reflect.ValueOf(source)
	if sourceValue.Type().AssignableTo(value.Type()) {
		value.Set(sourceValue)
		return nil
	}
	if value.Kind() == reflect.Pointer && sourceValue.Type().AssignableTo(value.Type().Elem()) {
		pointer := reflect.New(value.Type().Elem())
		pointer.Elem().Set(sourceValue)
		value.Set(pointer)
		return nil
	}
	return errors.New("unsupported scan assignment")
}

func TestStoreCreateAndValidationFailures(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	const sessionHash = "observed-session"
	db := &fakeDB{row: orderedCreateRow(t, now, "owner", sessionHash)}
	store := Store{DB: db, Now: func() time.Time { return now }}
	ctx := WithSessionAuthority(context.Background(), sessionHash)
	token, raw, err := store.Create(ctx, "owner", CreateInput{Name: "  automation ", Scope: ReadWrite})
	assertCreatedToken(t, token, raw, err, now)
	assertCreateTransaction(t, db)
	db.queries = 0
	_, _, err = store.Create(context.Background(), "owner", CreateInput{Name: "bad", Scope: "unknown"})
	if err == nil || errors.Is(err, ErrUnauthorized) || db.queries != 0 {
		t.Fatalf("invalid Create() error = %v, query count = %d", err, db.queries)
	}
}

func assertCreatedToken(t *testing.T, token Token, raw string, err error, now time.Time) {
	t.Helper()
	if err != nil || token.Name != "automation" || token.Scope != ReadWrite || token.CreatedAt != now || !strings.HasPrefix(raw, tokenPrefix) {
		t.Fatalf("Create() = (%+v, %q, %v)", token, raw[:min(len(raw), 12)], err)
	}
}

func assertCreateTransaction(t *testing.T, db *fakeDB) {
	t.Helper()
	if db.queries != 3 || db.begins != 1 || !committed(db) {
		t.Fatalf("queries=%d begins=%d committed=%t", db.queries, db.begins, committed(db))
	}
	if db.txOpts == nil || db.txOpts.IsoLevel != pgx.ReadCommitted {
		t.Fatalf("create transaction options = %+v, want explicit read committed", db.txOpts)
	}
}

func orderedCreateRow(t *testing.T, created time.Time, userID, sessionHash string) func(string, ...any) pgx.Row {
	t.Helper()
	step := 0
	return func(query string, args ...any) pgx.Row {
		step++
		switch step {
		case 1:
			return lockedAccountRow(t, userID, query, args...)
		case 2:
			if !strings.Contains(query, "clock_timestamp()") {
				t.Fatalf("session expiry must use revalidation time: %q", query)
			}
			return liveSessionRow(t, userID, sessionHash, query, args...)
		case 3:
			return insertedTokenRow(t, created, userID, query, args...)
		default:
			t.Fatalf("unexpected extra query %q", query)
			return scanRow(func(...any) error { return errors.New("unexpected query") })
		}
	}
}

func lockedAccountRow(t *testing.T, userID, query string, args ...any) pgx.Row {
	t.Helper()
	if !strings.Contains(query, "FROM users") || !strings.Contains(query, "FOR UPDATE") || len(args) != 1 || args[0] != userID {
		t.Fatalf("account lock = %q %#v", query, args)
	}
	return scanRow(func(dest ...any) error {
		*dest[0].(*string) = userID
		return nil
	})
}

func liveSessionRow(t *testing.T, userID, sessionHash, query string, args ...any) pgx.Row {
	t.Helper()
	if !strings.Contains(query, "FROM sessions") || !strings.Contains(query, "expires_at") || len(args) != 2 || args[0] != sessionHash || args[1] != userID {
		t.Fatalf("session lookup = %q %#v", query, args)
	}
	return scanRow(func(dest ...any) error {
		*dest[0].(*int) = 1
		return nil
	})
}

func insertedTokenRow(t *testing.T, created time.Time, userID, query string, args ...any) pgx.Row {
	t.Helper()
	if !strings.Contains(query, "INSERT INTO api_access_tokens") || len(args) != 6 || args[1] != userID {
		t.Fatalf("unexpected create SQL or args: %q %#v", query, args)
	}
	rawHash, ok := args[4].([]byte)
	if !ok || len(rawHash) != 32 {
		t.Fatalf("stored hash arg = %#v", args[4])
	}
	return scanRow(func(dest ...any) error { *dest[0].(*time.Time) = created; return nil })
}

func TestStoreListAndRevoke(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	expires := now.Add(time.Hour)
	db := &fakeDB{
		row: func(query string, args ...any) pgx.Row {
			if !strings.Contains(query, "count(*)") || args[0] != "owner" {
				t.Fatalf("unexpected count query: %q", query)
			}
			return scanRow(func(dest ...any) error { *dest[0].(*int) = 1; return nil })
		},
		rows: func(query string, args ...any) (pgx.Rows, error) {
			if !strings.Contains(query, "api_access_tokens") || args[0] != "owner" || args[1] != 20 || args[2] != 0 {
				t.Fatalf("unexpected token list query: %q, %#v", query, args)
			}
			return &fakeRows{rows: [][]any{{"token-id", "automation", ReadOnly, now, &expires, nil, nil}}}, nil
		},
		exec: func(query string, args ...any) (pgconn.CommandTag, error) {
			if !strings.Contains(query, "UPDATE api_access_tokens SET revoked_at") || args[0] != "token-id" || args[1] != "owner" {
				t.Fatalf("unexpected revoke query: %q, %#v", query, args)
			}
			return pgconn.NewCommandTag("UPDATE 1"), nil
		},
	}
	store := Store{DB: db}
	items, total, err := store.List(context.Background(), "owner", 1, 20)
	if err != nil || total != 1 || len(items) != 1 || items[0].Name != "automation" || items[0].ExpiresAt == nil || !items[0].ExpiresAt.Equal(expires) || items[0].LastUsedAt != nil {
		t.Fatalf("List() = (%+v, %d, %v)", items, total, err)
	}
	if err := store.Revoke(context.Background(), "owner", "token-id"); err != nil {
		t.Fatal(err)
	}
	db.exec = func(string, ...any) (pgconn.CommandTag, error) { return pgconn.NewCommandTag("UPDATE 0"), nil }
	if err := store.Revoke(context.Background(), "owner", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing Revoke() error = %v", err)
	}
	db.exec = func(string, ...any) (pgconn.CommandTag, error) {
		return pgconn.CommandTag{}, errors.New("database error")
	}
	if err := store.Revoke(context.Background(), "owner", "token-id"); err == nil {
		t.Fatal("database failure was ignored")
	}
}

func TestStoreAuthenticateChecksHashExpiryAndLastUse(t *testing.T) {
	id, raw, hash, err := issue()
	if err != nil {
		t.Fatal(err)
	}
	principal := Principal{TokenID: id, UserID: "owner-id", Name: "automation", Email: "owner@example.test", Scope: ReadOnly}
	updated := false
	db := &fakeDB{
		row: func(query string, args ...any) pgx.Row {
			if !strings.Contains(query, "JOIN users") {
				t.Fatalf("unexpected authentication query: %q", query)
			}
			return scanRow(func(dest ...any) error {
				*dest[0].(*[]byte) = hash[:]
				*dest[1].(*string) = principal.TokenID
				*dest[2].(*string) = principal.UserID
				*dest[3].(*string) = principal.Name
				*dest[4].(*Scope) = principal.Scope
				*dest[5].(*string) = principal.Email
				return nil
			})
		},
		exec: func(query string, args ...any) (pgconn.CommandTag, error) {
			if !strings.Contains(query, "SET last_used_at") || args[0] != principal.TokenID || !reflect.DeepEqual(args[1], hash[:]) {
				t.Fatalf("unexpected last-use query: %q, %#v", query, args)
			}
			updated = true
			return pgconn.NewCommandTag("UPDATE 1"), nil
		},
	}
	got, err := (&Store{DB: db}).Authenticate(context.Background(), raw)
	if err != nil || got != principal || !updated {
		t.Fatalf("Authenticate() = (%+v, %v), last-used update=%t", got, err, updated)
	}
	db.row = func(string, ...any) pgx.Row { return scanRow(func(...any) error { return pgx.ErrNoRows }) }
	if _, err := (&Store{DB: db}).Authenticate(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("unknown token error = %v", err)
	}
	db.row = func(string, ...any) pgx.Row {
		return scanRow(func(...any) error { return errors.New("database error") })
	}
	if _, err := (&Store{DB: db}).Authenticate(context.Background(), raw); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("database error = %v", err)
	}
	if _, err := (&Store{DB: db}).Authenticate(context.Background(), "malformed"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("malformed token error = %v", err)
	}
}

func TestStoreAuthenticateRejectsRevokedTokensAtLookup(t *testing.T) {
	_, raw, _, err := issue()
	if err != nil {
		t.Fatal(err)
	}
	db := &fakeDB{
		row: func(query string, _ ...any) pgx.Row {
			if !strings.Contains(query, "t.revoked_at IS NULL") {
				t.Fatalf("authentication lookup does not exclude revoked tokens: %q", query)
			}
			return scanRow(func(...any) error { return pgx.ErrNoRows })
		},
		exec: func(string, ...any) (pgconn.CommandTag, error) {
			t.Fatal("revoked token reached the last-used update")
			return pgconn.CommandTag{}, nil
		},
	}
	if _, err := (&Store{DB: db}).Authenticate(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("revoked token error = %v, want ErrInvalidToken", err)
	}
}

// A token missing from the authentication lookup must still appear with its
// original ID and revocation time in the owner's metadata.
func TestAC3RevokedTokenIsRefusedLikeAnUnknownOneAndStillListed(t *testing.T) {
	id, revoked, _, err := issue()
	if err != nil {
		t.Fatal(err)
	}
	_, unknown, _, err := issue()
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	store := revokedTokenStore(t, id, when)
	for _, raw := range []string{revoked, unknown} {
		principal, err := store.Authenticate(t.Context(), raw)
		if err != ErrInvalidToken || principal != (Principal{}) {
			t.Fatal("both tokens must return ErrInvalidToken without an identity")
		}
	}
	assertRevokedTokenListed(t, store, id, when)
}

func assertRevokedTokenListed(t *testing.T, store *Store, id string, when time.Time) {
	t.Helper()
	items, total, err := store.List(t.Context(), "owner", 1, 10)
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatal("the owner's token list must include the revoked token")
	}
	if items[0].ID != id || items[0].RevokedAt == nil || !items[0].RevokedAt.Equal(when) {
		t.Fatal("the revoked token must keep its original ID and revocation time")
	}
}

func revokedTokenStore(t *testing.T, id string, when time.Time) *Store {
	t.Helper()
	return &Store{DB: &fakeDB{
		row: func(query string, args ...any) pgx.Row {
			if strings.Contains(query, "count(*)") {
				if strings.Contains(query, "revoked_at IS NULL") {
					t.Fatal("the listing count excludes revoked tokens")
				}
				return scanRow(func(dest ...any) error { *dest[0].(*int) = 1; return nil })
			}
			if args[0] == id && !strings.Contains(query, "t.revoked_at IS NULL") {
				t.Fatal("authentication includes the revoked token")
			}
			return scanRow(func(...any) error { return pgx.ErrNoRows })
		},
		exec: func(string, ...any) (pgconn.CommandTag, error) {
			t.Fatal("a refused token reached the last-used update")
			return pgconn.CommandTag{}, nil
		},
		rows: func(query string, _ ...any) (pgx.Rows, error) {
			if strings.Contains(query, "revoked_at IS NULL") || !strings.Contains(query, "revoked_at") {
				t.Fatal("the listing must return revoked tokens and their revocation times")
			}
			return &fakeRows{rows: [][]any{{id, "automation", ReadOnly, when.Add(-time.Hour), nil, nil, &when}}}, nil
		},
	}}
}

func TestStoreCreateAndListDatabaseFailures(t *testing.T) {
	db := &fakeDB{row: insertFailsAfterAuthority}
	store := &Store{DB: db}
	expires := time.Now().Add(time.Hour)
	ctx := WithSessionAuthority(context.Background(), "observed-session")
	_, _, err := store.Create(ctx, "owner", CreateInput{Name: "automation", Scope: ReadOnly, ExpiresAt: &expires})
	if err == nil || errors.Is(err, ErrUnauthorized) || db.queries != 3 || committed(db) {
		t.Fatal("Create ignored insert failure")
	}
	countFailure := &fakeDB{row: func(string, ...any) pgx.Row {
		return scanRow(func(...any) error { return errors.New("count failed") })
	}}
	if _, _, err := (&Store{DB: countFailure}).List(context.Background(), "owner", 1, 20); err == nil {
		t.Fatal("List ignored count failure")
	}
	queryFailure := &fakeDB{
		row: func(string, ...any) pgx.Row {
			return scanRow(func(dest ...any) error { *dest[0].(*int) = 1; return nil })
		},
		rows: func(string, ...any) (pgx.Rows, error) { return nil, errors.New("query failed") },
	}
	if _, _, err := (&Store{DB: queryFailure}).List(context.Background(), "owner", 1, 20); err == nil {
		t.Fatal("List ignored page query failure")
	}
	scanFailure := &fakeDB{
		row: func(string, ...any) pgx.Row {
			return scanRow(func(dest ...any) error { *dest[0].(*int) = 1; return nil })
		},
		rows: func(string, ...any) (pgx.Rows, error) { return &fakeRows{rows: [][]any{{"too-few-values"}}}, nil },
	}
	if _, _, err := (&Store{DB: scanFailure}).List(context.Background(), "owner", 1, 20); err == nil {
		t.Fatal("List ignored row scan failure")
	}
}

func insertFailsAfterAuthority(query string, _ ...any) pgx.Row {
	if strings.Contains(query, "INSERT INTO api_access_tokens") {
		return scanRow(func(...any) error { return errors.New("insert failed") })
	}
	return scanRow(func(dest ...any) error { return assignPresent(dest[0]) })
}

func assignPresent(dest any) error {
	switch value := dest.(type) {
	case *string:
		*value = "owner"
	case *int:
		*value = 1
	default:
		return errors.New("unexpected create scan")
	}
	return nil
}

func TestStoreCreateRefusesWhenTheSessionIsGone(t *testing.T) {
	db := &fakeDB{row: func(query string, args ...any) pgx.Row {
		if strings.Contains(query, "FROM sessions") {
			return scanRow(func(...any) error { return pgx.ErrNoRows })
		}
		return lockedAccountRow(t, "owner", query, args...)
	}}
	ctx := WithSessionAuthority(context.Background(), "observed-session")
	_, _, err := (&Store{DB: db}).Create(ctx, "owner", CreateInput{Name: "automation", Scope: ReadOnly})
	if !errors.Is(err, ErrUnauthorized) || db.queries != 2 || committed(db) {
		t.Fatalf("ended session error=%v queries=%d committed=%t", err, db.queries, committed(db))
	}
}

func TestStoreCreateRefusesWhenTheAccountRowIsGone(t *testing.T) {
	db := &fakeDB{row: func(string, ...any) pgx.Row {
		return scanRow(func(...any) error { return pgx.ErrNoRows })
	}}
	ctx := WithSessionAuthority(context.Background(), "observed-session")
	_, _, err := (&Store{DB: db}).Create(ctx, "owner", CreateInput{Name: "automation", Scope: ReadOnly})
	if !errors.Is(err, ErrUnauthorized) || db.queries != 1 || committed(db) {
		t.Fatalf("missing account error=%v queries=%d committed=%t", err, db.queries, committed(db))
	}
}

func TestStoreCreateRechecksExpiryAfterAccountLockWait(t *testing.T) {
	start := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	expires := start.Add(time.Minute)
	ctx := WithSessionAuthority(context.Background(), "observed-session")
	input := CreateInput{Name: "automation", Scope: ReadOnly, ExpiresAt: &expires}
	_, _, early := (&Store{DB: &fakeDB{}, Now: func() time.Time { return expires }}).Create(ctx, "owner", input)
	for _, tc := range []struct {
		name  string
		wait  time.Duration
		valid bool
	}{
		{name: "expired during lock wait", wait: 2 * time.Minute},
		{name: "still valid after lock wait", wait: 30 * time.Second, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := start
			var steps []string
			db := &fakeDB{row: lockWaitCreateRow(t, &clock, tc.wait, start, &steps)}
			store := Store{DB: db, Now: func() time.Time { return clock }}
			token, raw, err := store.Create(ctx, "owner", input)
			if tc.valid {
				assertCreatedWithExpiry(t, db, steps, token, raw, err, expires)
				return
			}
			assertRejectedAfterLockWait(t, db, steps, token, raw, err, early)
		})
	}
}

// lockWaitCreateRow advances the store clock while the account lock is held, simulating a wait behind a reset.
func lockWaitCreateRow(t *testing.T, clock *time.Time, wait time.Duration, created time.Time, steps *[]string) func(string, ...any) pgx.Row {
	t.Helper()
	return func(query string, args ...any) pgx.Row {
		switch {
		case strings.Contains(query, "FOR UPDATE"):
			*steps = append(*steps, "lock")
			*clock = clock.Add(wait)
			return lockedAccountRow(t, "owner", query, args...)
		case strings.Contains(query, "FROM sessions"):
			*steps = append(*steps, "session")
			return liveSessionRow(t, "owner", "observed-session", query, args...)
		}
		*steps = append(*steps, "insert")
		return insertedTokenRow(t, created, "owner", query, args...)
	}
}

func assertRejectedAfterLockWait(t *testing.T, db *fakeDB, steps []string, token Token, raw string, err, early error) {
	t.Helper()
	if early != ErrInvalidInput || err != ErrInvalidInput {
		t.Fatalf("expired-after-lock error = %v, want %v", err, early)
	}
	if !reflect.DeepEqual(token, Token{}) || raw != "" {
		t.Fatalf("expired-after-lock returned token %+v with raw length %d", token, len(raw))
	}
	if !reflect.DeepEqual(steps, []string{"lock", "session"}) || db.begins != 1 || committed(db) {
		t.Fatalf("steps=%v begins=%d committed=%t, want lock and session read without insert or commit", steps, db.begins, committed(db))
	}
}

func assertCreatedWithExpiry(t *testing.T, db *fakeDB, steps []string, token Token, raw string, err error, expires time.Time) {
	t.Helper()
	if err != nil || !strings.HasPrefix(raw, tokenPrefix) || token.ExpiresAt == nil || !token.ExpiresAt.Equal(expires) {
		t.Fatalf("still-valid Create() token=%+v raw length=%d err=%v", token, len(raw), err)
	}
	if !reflect.DeepEqual(steps, []string{"lock", "session", "insert"}) || !committed(db) {
		t.Fatalf("steps=%v committed=%t, want full committed create", steps, committed(db))
	}
}

func TestStoreCreateRefusesWithoutSessionAuthority(t *testing.T) {
	db := &fakeDB{row: func(string, ...any) pgx.Row {
		t.Fatal("create queried the database without a session")
		return nil
	}}
	input := CreateInput{Name: "automation", Scope: ReadOnly}
	_, _, err := (&Store{DB: db}).Create(context.Background(), "owner", input)
	if !errors.Is(err, ErrUnauthorized) || db.queries != 0 || db.begins != 0 {
		t.Fatalf("missing session error=%v queries=%d begins=%d", err, db.queries, db.begins)
	}
	_, _, err = (&Store{DB: db}).Create(WithSessionAuthority(context.Background(), ""), "owner", input)
	if !errors.Is(err, ErrUnauthorized) || db.queries != 0 || db.begins != 0 {
		t.Fatalf("empty session error=%v queries=%d begins=%d", err, db.queries, db.begins)
	}
}

func TestStoreCreateKeepsDatabaseFailuresDistinctFromUnauthorized(t *testing.T) {
	db := &fakeDB{row: func(string, ...any) pgx.Row {
		return scanRow(func(...any) error { return errors.New("database error") })
	}}
	ctx := WithSessionAuthority(context.Background(), "observed-session")
	_, _, err := (&Store{DB: db}).Create(ctx, "owner", CreateInput{Name: "automation", Scope: ReadOnly})
	if err == nil || errors.Is(err, ErrUnauthorized) || strings.Contains(err.Error(), "reset") {
		t.Fatalf("database error = %v", err)
	}
}

func TestStoreAuthenticateRejectsHashMismatchAndLastUseFailures(t *testing.T) {
	id, raw, _, err := issue()
	if err != nil {
		t.Fatal(err)
	}
	row := func(hash []byte) pgx.Row {
		return scanRow(func(dest ...any) error {
			*dest[0].(*[]byte) = hash
			*dest[1].(*string) = id
			*dest[2].(*string) = "owner-id"
			*dest[3].(*string) = "automation"
			*dest[4].(*Scope) = ReadOnly
			*dest[5].(*string) = "owner@example.test"
			return nil
		})
	}
	wrongHash := &fakeDB{row: func(string, ...any) pgx.Row { return row(make([]byte, 32)) }}
	if _, err := (&Store{DB: wrongHash}).Authenticate(context.Background(), raw); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("hash mismatch error = %v", err)
	}
	correct := digest(raw)
	for _, result := range []struct {
		tag pgconn.CommandTag
		err error
	}{{err: errors.New("update failed")}, {tag: pgconn.NewCommandTag("UPDATE 0")}} {
		db := &fakeDB{
			row:  func(string, ...any) pgx.Row { return row(correct[:]) },
			exec: func(string, ...any) (pgconn.CommandTag, error) { return result.tag, result.err },
		}
		_, err := (&Store{DB: db}).Authenticate(context.Background(), raw)
		if result.err != nil && !errors.Is(err, ErrUnavailable) || result.err == nil && !errors.Is(err, ErrInvalidToken) {
			t.Errorf("Authenticate update result (%v, %v) error = %v", result.tag, result.err, err)
		}
	}
}
