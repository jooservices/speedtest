package alerts

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
)

const createRuleOperation = "create-alert-rule"

// CreateRule implements the OpenAPI 24-hour idempotency contract. The replay
// response is encrypted in the existing api_idempotency store.
func (s *Store) CreateRule(ctx context.Context, principal, key string, in RuleInput) (json.RawMessage, bool, error) {
	clean, err := NormalizeRule(in)
	if err != nil {
		return nil, false, err
	}
	scope, err := newIdempotentScope(principal, createRuleOperation, key, clean)
	if err != nil {
		return nil, false, err
	}
	tx, replay, err := s.beginIdempotent(ctx, scope)
	if err != nil {
		return nil, false, err
	}
	if tx == nil {
		return json.RawMessage(replay), true, nil
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	return s.storeNewRule(ctx, tx, clean, scope)
}

// idempotentScope is one principal's Idempotency-Key for one operation, with the hash of the normalized request it
// first accompanied. Only hashes are stored, and the replay response is sealed to principal, operation and key hash.
type idempotentScope struct {
	principal   string
	operation   string
	keyHash     string
	requestHash string
}

// binding is the principal, operation and key hash the advisory lock and the replay AAD are derived from. For
// create-alert-rule it is byte-for-byte what both always used, so existing locks and stored replays are unchanged.
func (scope idempotentScope) binding() string {
	return scope.principal + "\x00" + scope.operation + "\x00" + scope.keyHash
}

// newIdempotentScope validates principal and key and hashes the normalized request. request must marshal
// deterministically, so equal normalized inputs always yield the same request hash.
func newIdempotentScope(principal, operation, key string, request any) (idempotentScope, error) {
	if principal == "" || key == "" || len(key) > 128 {
		return idempotentScope{}, ErrInvalid
	}
	requestJSON, err := json.Marshal(request)
	if err != nil {
		return idempotentScope{}, err
	}
	requestSum := sha256.Sum256(requestJSON)
	keySum := sha256.Sum256([]byte(key))
	return idempotentScope{principal: principal, operation: operation, keyHash: hex.EncodeToString(keySum[:]),
		requestHash: hex.EncodeToString(requestSum[:])}, nil
}

// beginIdempotent opens a transaction holding the scope's advisory lock, so concurrent requests under one key run one
// at a time. A live record for the scope is committed and returned as its decrypted response with a nil transaction,
// or rejected with ErrConflict when it was stored for a different request. Otherwise expired records are pruned and
// the open transaction is returned: the caller performs its work and finishIdempotent in it, so the work and its replay
// record commit together or not at all.
func (s *Store) beginIdempotent(ctx context.Context, scope idempotentScope) (pgx.Tx, []byte, error) {
	if len(s.AppKey) != 32 {
		return nil, nil, errors.New("alert idempotency key is unavailable")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	replay, found, err := s.lockIdempotent(ctx, tx, scope)
	if err != nil {
		_ = tx.Rollback(context.Background())
		return nil, nil, err
	}
	if !found {
		return tx, nil, nil
	}
	if err = tx.Commit(ctx); err != nil {
		_ = tx.Rollback(context.Background())
		return nil, nil, err
	}
	return nil, replay, nil
}

// lockIdempotent takes the scope's transaction advisory lock and reads its live record, if any.
func (s *Store) lockIdempotent(ctx context.Context, tx pgx.Tx, scope idempotentScope) ([]byte, bool, error) {
	lockSum := sha256.Sum256([]byte(scope.binding()))
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(binary.BigEndian.Uint64(lockSum[:8]))); err != nil {
		return nil, false, err
	}
	var storedHash string
	var ciphertext []byte
	err := tx.QueryRow(ctx, `SELECT request_hash,response_ciphertext FROM api_idempotency
		WHERE principal=$1 AND operation=$2 AND key_hash=$3 AND expires_at>now() FOR UPDATE`, scope.principal, scope.operation, scope.keyHash).Scan(&storedHash, &ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, pruneIdempotency(ctx, tx, scope)
	}
	if err != nil {
		return nil, false, err
	}
	if storedHash != scope.requestHash {
		return nil, false, ErrConflict
	}
	response, err := s.decryptReplay(ciphertext, scope)
	return response, err == nil, err
}

// pruneIdempotency removes the scope's own expired record and a bounded batch of other expired records.
func pruneIdempotency(ctx context.Context, tx pgx.Tx, scope idempotentScope) error {
	if _, err := tx.Exec(ctx, `DELETE FROM api_idempotency WHERE principal=$1 AND operation=$2 AND key_hash=$3 AND expires_at<=now()`, scope.principal, scope.operation, scope.keyHash); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM api_idempotency WHERE ctid IN
		(SELECT ctid FROM api_idempotency WHERE expires_at<=now() ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED)`)
	return err
}

// finishIdempotent seals response to the scope, records it for 24 hours and commits tx, so the operation's writes and
// its replay record become visible together. A cancelled request commits nothing.
func (s *Store) finishIdempotent(ctx context.Context, tx pgx.Tx, scope idempotentScope, response []byte) error {
	sealed, err := s.encryptReplay(response, scope)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO api_idempotency
		(principal,operation,key_hash,request_hash,response_ciphertext,expires_at)
		VALUES ($1,$2,$3,$4,$5,now()+interval '24 hours')`, scope.principal, scope.operation, scope.keyHash, scope.requestHash, sealed); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) createRuleTx(ctx context.Context, tx pgx.Tx, in RuleInput) (Rule, error) {
	if err := checkNodeIDs(ctx, tx, in); err != nil {
		return Rule{}, err
	}
	id, err := s.newUUID()
	if err != nil {
		return Rule{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO alert_rules(id,name,metric,op,value,for_tests,node_ids,severity,channels,enabled,engine)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''))`, id, in.Name, in.Metric, in.Op, in.Value, in.ForTests,
		ruleNodeIDs(in), in.Severity, in.Channels, in.Enabled, in.Engine); err != nil {
		return Rule{}, err
	}
	r, err := scanRule(tx.QueryRow(ctx, `SELECT `+ruleColumns+` FROM alert_rules WHERE id=$1`, id))
	return r, err
}

func (s *Store) newUUID() (string, error) {
	var value [16]byte
	if _, err := io.ReadFull(s.random(), value[:]); err != nil {
		return "", fmt.Errorf("generate alert identifier: %w", err)
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	var encoded [36]byte
	hex.Encode(encoded[0:8], value[0:4])
	hex.Encode(encoded[9:13], value[4:6])
	hex.Encode(encoded[14:18], value[6:8])
	hex.Encode(encoded[19:23], value[8:10])
	hex.Encode(encoded[24:36], value[10:16])
	encoded[8], encoded[13], encoded[18], encoded[23] = '-', '-', '-', '-'
	return string(encoded[:]), nil
}

func (s *Store) encryptReplay(plain []byte, scope idempotentScope) ([]byte, error) {
	block, err := aes.NewCipher(s.AppKey)
	if err != nil {
		return nil, errors.New("initialize alert idempotency encryption")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("initialize alert idempotency encryption")
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(s.random(), nonce); err != nil {
		return nil, errors.New("generate alert idempotency nonce")
	}
	return append(nonce, aead.Seal(nil, nonce, plain, idempotencyAAD(scope))...), nil
}

func (s *Store) decryptReplay(ciphertext []byte, scope idempotentScope) ([]byte, error) {
	block, err := aes.NewCipher(s.AppKey)
	if err != nil {
		return nil, errors.New("initialize alert idempotency decryption")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil || len(ciphertext) < aead.NonceSize()+aead.Overhead() {
		return nil, errors.New("stored alert idempotency response is invalid")
	}
	nonce, encrypted := ciphertext[:aead.NonceSize()], ciphertext[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, encrypted, idempotencyAAD(scope))
	if err != nil {
		return nil, errors.New("stored alert idempotency response cannot be decrypted")
	}
	return plain, nil
}

// idempotencyAAD binds a sealed response to its principal, operation and key hash. For create-alert-rule these are the
// bytes records were always sealed with, so stored replays stay readable.
func idempotencyAAD(scope idempotentScope) []byte {
	return []byte(scope.binding())
}

func (s *Store) storeNewRule(ctx context.Context, tx pgx.Tx, clean RuleInput, scope idempotentScope) (json.RawMessage, bool, error) {
	rule, err := s.createRuleTx(ctx, tx, clean)
	if err != nil {
		return nil, false, err
	}
	responseJSON, err := json.Marshal(rule)
	if err != nil {
		return nil, false, err
	}
	if err = s.finishIdempotent(ctx, tx, scope, responseJSON); err != nil {
		return nil, false, err
	}
	return json.RawMessage(responseJSON), false, nil
}
