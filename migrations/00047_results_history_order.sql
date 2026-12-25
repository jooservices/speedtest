-- +goose Up
-- JOOST-272: support descending history pagination, including the ID tie-breaker.
-- Per-node latest reads keep their existing order and index choices.
CREATE INDEX results_ts_id_idx ON results (ts DESC NULLS LAST, id DESC);

-- +goose Down
DROP INDEX results_ts_id_idx;
