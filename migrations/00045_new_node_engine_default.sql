-- Migration 45 lets a NEW node adopt the fleet engine preference once its agent confirms that engine.
-- CreateNode snapshots a supported non-Ookla preference into pending_default_engine. The first heartbeat
-- with a non-empty capability list consumes it exactly once, whether or not the node switches.
-- Existing rows keep NULL, so every older node is a permanent no-op. There is no backfill.

-- +goose Up
-- A nullable column without a default does not rewrite the table. The inline CHECK constraint is
-- still validated by a full scan of nodes, which holds the ALTER TABLE lock; every existing row is NULL and passes.
ALTER TABLE nodes ADD COLUMN pending_default_engine text
    CHECK (pending_default_engine IN ('librespeed'));

-- +goose Down
-- Unconsumed markers are discarded. Those nodes stay on their current (ookla) primary, which is the safe outcome.
ALTER TABLE nodes DROP COLUMN pending_default_engine;
