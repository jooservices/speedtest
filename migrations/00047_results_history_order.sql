-- +goose Up
-- JOOST-272: match latest-result and history pagination order, including the ID tie-breaker.
CREATE INDEX results_ts_id_idx ON results (ts DESC NULLS LAST, id DESC);

-- +goose Down
DROP INDEX results_ts_id_idx;
