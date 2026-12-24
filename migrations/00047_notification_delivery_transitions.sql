-- +goose Up
-- JOOST-222 delivery metrics.
-- submitted_at: first observed submission time, kept across later polls and terminal states.
-- Rows already 'submitted' are backfilled with migration time, which is only a lower bound
-- on their real age.
-- notification_delivery_transitions: durable counters of status changes into failed/uncertain,
-- seeded at zero. They are never derived from surviving failed rows, so cleaning old
-- deliveries does not lower them. The worker increments them in its settle transaction;
-- no triggers.
-- Backwards compatible: the previous worker ignores the new column and table.
ALTER TABLE notification_deliveries ADD COLUMN submitted_at timestamptz;
UPDATE notification_deliveries SET submitted_at = now() WHERE status = 'submitted';
CREATE TABLE notification_delivery_transitions (
    outcome text PRIMARY KEY CHECK (outcome IN ('failed','uncertain')),
    total bigint NOT NULL DEFAULT 0 CHECK (total >= 0)
);
INSERT INTO notification_delivery_transitions (outcome, total) VALUES ('failed', 0), ('uncertain', 0);

-- +goose Down
-- Revert the worker before downgrading. The new worker requires these objects.
-- Downgrading drops the counters and submitted_at. The counters reset to zero after a
-- re-upgrade; increase()-based rules treat that as a counter reset.
DROP TABLE notification_delivery_transitions;
ALTER TABLE notification_deliveries DROP COLUMN submitted_at;
