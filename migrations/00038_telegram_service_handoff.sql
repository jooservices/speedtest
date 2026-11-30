-- +goose Up
-- A rendered payload is committed before the first remote POST so a lost reply
-- can be replayed with the same idempotency key and identical bytes.
ALTER TABLE notification_deliveries
    ADD COLUMN service_route boolean NOT NULL DEFAULT false,
    ADD COLUMN service_may_have_posted boolean NOT NULL DEFAULT false,
    ADD COLUMN service_text text,
    ADD COLUMN service_receipt_id uuid,
    ADD COLUMN service_destination_id uuid,
    ADD COLUMN service_binding_hash bytea,
    ADD COLUMN service_failure_streak integer NOT NULL DEFAULT 0;
ALTER TABLE notification_deliveries DROP CONSTRAINT notification_deliveries_status_check;
ALTER TABLE notification_deliveries ADD CONSTRAINT notification_deliveries_status_check
    CHECK (status IN ('pending','submitted','sent','failed','uncertain'));
ALTER TABLE notification_deliveries ADD CONSTRAINT notification_deliveries_submitted_receipt_check
    CHECK (status <> 'submitted' OR (service_route AND service_may_have_posted AND service_receipt_id IS NOT NULL));
ALTER TABLE notification_deliveries ADD CONSTRAINT notification_deliveries_service_binding_check
    CHECK (service_text IS NULL OR (service_route AND service_destination_id IS NOT NULL AND length(service_binding_hash)=32));
ALTER TABLE notification_deliveries ADD CONSTRAINT notification_deliveries_service_route_check
    CHECK (NOT service_may_have_posted OR service_route);
DROP INDEX notification_deliveries_due_idx;
CREATE INDEX notification_deliveries_due_idx
    ON notification_deliveries(next_attempt_at,id) WHERE status IN ('pending','submitted');

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM notification_deliveries WHERE (service_route AND status='pending') OR service_text IS NOT NULL OR status IN ('submitted','uncertain')) THEN
        RAISE EXCEPTION 'Resolve shared-service deliveries before rollback to avoid duplicate Telegram messages';
    END IF;
END $$;
-- +goose StatementEnd
DROP INDEX notification_deliveries_due_idx;
CREATE INDEX notification_deliveries_due_idx
    ON notification_deliveries(next_attempt_at,id) WHERE status='pending';
ALTER TABLE notification_deliveries DROP CONSTRAINT notification_deliveries_submitted_receipt_check;
ALTER TABLE notification_deliveries DROP CONSTRAINT notification_deliveries_service_binding_check;
ALTER TABLE notification_deliveries DROP CONSTRAINT notification_deliveries_service_route_check;
ALTER TABLE notification_deliveries DROP CONSTRAINT notification_deliveries_status_check;
ALTER TABLE notification_deliveries ADD CONSTRAINT notification_deliveries_status_check
    CHECK (status IN ('pending','sent','failed'));
ALTER TABLE notification_deliveries DROP COLUMN service_receipt_id, DROP COLUMN service_text,
    DROP COLUMN service_destination_id, DROP COLUMN service_binding_hash,
    DROP COLUMN service_failure_streak, DROP COLUMN service_may_have_posted, DROP COLUMN service_route;
