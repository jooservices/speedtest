-- +goose Up
-- Why a pending delivery is waiting. Only quiet_hours is known. NULL means no known hold,
-- including rows written before this column existed; there is deliberately no backfill.
ALTER TABLE notification_deliveries ADD COLUMN hold_reason text
	CONSTRAINT notification_deliveries_hold_reason_check CHECK (hold_reason IN ('quiet_hours'));

-- +goose Down
ALTER TABLE notification_deliveries DROP COLUMN hold_reason;
