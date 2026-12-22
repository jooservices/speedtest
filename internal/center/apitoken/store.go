package apitoken

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrInvalidToken = errors.New("invalid API token")
	ErrNotFound     = errors.New("API token not found")
	ErrUnavailable  = errors.New("could not verify API token")
	// ErrUnauthorized means the caller's authority does not hold at the moment of the write.
	ErrUnauthorized   = errors.New("unauthorized")
	errCouldNotCreate = errors.New("could not create API token")
	// ErrInvalidInput means the token request failed validation, either up front or after the account lock wait.
	ErrInvalidInput = errors.New("invalid API token input")
)

// DB is the database surface used by the token store.
type DB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// Store persists API tokens and tracks successful uses.
type Store struct {
	DB  DB
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Create stores a digest and returns the raw bearer token once.
// The session hash in ctx is only the key observed when the request was authorized. The insert locks the account
// and re-reads that session, so a credential reset that already committed cannot be followed by this write.
func (s *Store) Create(ctx context.Context, userID string, input CreateInput) (Token, string, error) {
	input, valid := normalizedInput(input, s.now())
	if !valid {
		return Token{}, "", ErrInvalidInput
	}
	sessionHash, ok := SessionAuthorityFromContext(ctx)
	if !ok {
		return Token{}, "", ErrUnauthorized
	}
	id, raw, hash, err := issue()
	if err != nil {
		return Token{}, "", errors.New("could not issue API token")
	}
	created, err := s.insertAuthorized(ctx, userID, sessionHash, id, hash, input)
	if err != nil {
		return Token{}, "", err
	}
	return Token{ID: id, Name: input.Name, Scope: input.Scope, CreatedAt: created.UTC(), ExpiresAt: input.ExpiresAt}, raw, nil
}

// insertAuthorized takes the same account lock as a credential reset, then reads the session and inserts.
// A reset holds that lock across revocation and session deletion, so the two transactions cannot overlap.
// Read committed is explicit so the session read after a lock wait takes a fresh snapshot regardless of the default.
// The input is revalidated with a fresh clock once authority holds, because the lock wait can outlast the expiry.
func (s *Store) insertAuthorized(ctx context.Context, userID, sessionHash, id string, hash [32]byte, input CreateInput) (time.Time, error) {
	tx, err := s.DB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return time.Time{}, errCouldNotCreate
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := holdAccount(ctx, tx, userID); err != nil {
		return time.Time{}, err
	}
	if err := requireLiveSession(ctx, tx, sessionHash, userID); err != nil {
		return time.Time{}, err
	}
	if !ValidInput(input, s.now()) {
		return time.Time{}, ErrInvalidInput
	}
	created, err := insertAccessToken(ctx, tx, id, userID, hash, input)
	if err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, errCouldNotCreate
	}
	return created, nil
}

func holdAccount(ctx context.Context, tx pgx.Tx, userID string) error {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM users WHERE id=$1 FOR UPDATE`, userID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthorized
	}
	if err != nil {
		return errCouldNotCreate
	}
	return nil
}

func requireLiveSession(ctx context.Context, tx pgx.Tx, sessionHash, userID string) error {
	var present int
	err := tx.QueryRow(ctx, `SELECT 1 FROM sessions WHERE token_hash=$1 AND user_id=$2 AND expires_at>clock_timestamp()`, sessionHash, userID).Scan(&present)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthorized
	}
	if err != nil {
		return errCouldNotCreate
	}
	return nil
}

func insertAccessToken(ctx context.Context, tx pgx.Tx, id, userID string, hash [32]byte, input CreateInput) (time.Time, error) {
	var created time.Time
	err := tx.QueryRow(ctx, `INSERT INTO api_access_tokens(id,user_id,name,scope,token_hash,expires_at)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING created_at`, id, userID, input.Name, input.Scope, hash[:], input.ExpiresAt).Scan(&created)
	if err != nil {
		return time.Time{}, errCouldNotCreate
	}
	return created, nil
}

// List returns one page of the owner's token metadata, never a token value or hash.
func (s *Store) List(ctx context.Context, userID string, page, size int) ([]Token, int, error) {
	var total int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM api_access_tokens WHERE user_id=$1`, userID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.Query(ctx, `SELECT id::text,name,scope,created_at,expires_at,last_used_at,revoked_at
		FROM api_access_tokens WHERE user_id=$1 ORDER BY created_at DESC,id LIMIT $2 OFFSET $3`, userID, size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Token, error) {
		var item Token
		err := row.Scan(&item.ID, &item.Name, &item.Scope, &item.CreatedAt, &item.ExpiresAt, &item.LastUsedAt, &item.RevokedAt)
		item.CreatedAt = item.CreatedAt.UTC()
		return item, err
	})
	if items == nil {
		items = []Token{}
	}
	return items, total, err
}

// Revoke revokes an active token owned by userID.
func (s *Store) Revoke(ctx context.Context, userID, id string) error {
	tag, err := s.DB.Exec(ctx, `UPDATE api_access_tokens SET revoked_at=now() WHERE id=$1 AND user_id=$2 AND revoked_at IS NULL`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// Authenticate verifies a token in constant time and advances its last-used time.
func (s *Store) Authenticate(ctx context.Context, raw string) (Principal, error) {
	id, ok := parse(raw)
	if !ok {
		_ = matches(make([]byte, 32), raw)
		return Principal{}, ErrInvalidToken
	}
	var stored []byte
	var principal Principal
	err := s.DB.QueryRow(ctx, `SELECT t.token_hash,t.id::text,t.user_id::text,t.name,t.scope,u.email
		FROM api_access_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.id=$1 AND t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at>now())`, id).
		Scan(&stored, &principal.TokenID, &principal.UserID, &principal.Name, &principal.Scope, &principal.Email)
	if errors.Is(err, pgx.ErrNoRows) {
		stored = make([]byte, 32)
	}
	valid := matches(stored, raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnavailable
	}
	if !valid {
		return Principal{}, ErrInvalidToken
	}
	tag, err := s.DB.Exec(ctx, `UPDATE api_access_tokens SET last_used_at=now()
		WHERE id=$1 AND token_hash=$2 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>now())`, id, stored)
	if err != nil {
		return Principal{}, ErrUnavailable
	}
	if tag.RowsAffected() != 1 {
		return Principal{}, ErrInvalidToken
	}
	return principal, nil
}
