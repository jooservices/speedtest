package report

import (
	"context"
	"errors"

	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

// SaveSkip durably records a validated skip for a later heartbeat. Saving a
// skip identical to a pending one is harmless. The backlog keeps at most
// cfg.MaxResults skips; older skips are evicted in the same transaction.
func (s *Spool) SaveSkip(sk slotevidence.Skip) error {
	if !sk.Valid() {
		return errors.New("invalid skip")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec(`INSERT INTO skip_state(engine,revision,from_minute,through_minute) VALUES(?,?,?,?)
		ON CONFLICT(engine,revision,from_minute,through_minute) DO NOTHING`,
		sk.Engine, sk.Revision, sk.From, sk.Through); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM skip_state WHERE seq<=(SELECT seq FROM skip_state ORDER BY seq DESC LIMIT 1 OFFSET ?)`, s.cfg.MaxResults)
	if err != nil {
		return err
	}
	dropped, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if dropped > 0 {
		s.logger.Warn("skip backlog cap reached; dropped oldest unsent skips", "dropped", dropped)
	}
	return nil
}

// PendingSkips returns up to slotevidence.MaxSkips of the oldest
// unacknowledged skips in sequence order, with the sequence of the last skip
// returned, or 0 when none are pending.
func (s *Spool) PendingSkips() ([]slotevidence.Skip, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT seq,engine,revision,from_minute,through_minute FROM skip_state ORDER BY seq LIMIT ?`, slotevidence.MaxSkips)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []slotevidence.Skip
	var last int64
	for rows.Next() {
		var sk slotevidence.Skip
		if err := rows.Scan(&last, &sk.Engine, &sk.Revision, &sk.From, &sk.Through); err != nil {
			return nil, 0, err
		}
		if !sk.Valid() {
			return nil, 0, errors.New("invalid durable skip")
		}
		out = append(out, sk)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, last, nil
}

// AckSkips removes pending skips with sequences up to throughSeq. Replaying an
// acknowledgement is harmless because later skips always receive higher,
// never reused sequences.
func (s *Spool) AckSkips(throughSeq int64) error {
	if throughSeq < 0 {
		return errors.New("skip sequence must not be negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var assigned int64
	if err = tx.QueryRow(`SELECT coalesce((SELECT seq FROM sqlite_sequence WHERE name='skip_state'),0)`).Scan(&assigned); err != nil {
		return err
	}
	if throughSeq > assigned {
		return errors.New("skip sequence was never assigned")
	}
	if _, err = tx.Exec(`DELETE FROM skip_state WHERE seq<=?`, throughSeq); err != nil {
		return err
	}
	return tx.Commit()
}
