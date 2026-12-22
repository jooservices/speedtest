-- Migration 41 adds two things:
-- 1. Per-engine schedule evidence (valid_since) so Ookla can be estimated as a secondary engine.
-- 2. A guard against legacy writers that would mirror a non-primary schedule.

-- +goose Up
-- These are two statements so pre-existing rows keep NULL instead of receiving the migration time.
ALTER TABLE engine_schedules ADD COLUMN valid_since timestamptz;
ALTER TABLE engine_schedules ALTER COLUMN valid_since SET DEFAULT now();

-- Recreate any legacy mirror that was already missing before this migration, using the primary
-- engine schedule. An older binary that updates schedules then matches a row instead of zero rows.
-- Existing mirrors are left untouched, and no table lock is needed.
INSERT INTO schedules (node_id, interval_minutes, offset_minutes, enabled, revision)
SELECT e.node_id, e.interval_minutes, e.offset_minutes, e.enabled, e.revision
FROM nodes n JOIN engine_schedules e ON e.node_id = n.id AND e.engine = n.primary_engine
ON CONFLICT (node_id) DO NOTHING;

-- +goose StatementBegin
CREATE FUNCTION engine_schedules_stamp_valid_since() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.valid_since := now();
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER engine_schedules_valid_since
    BEFORE UPDATE ON engine_schedules FOR EACH ROW
    WHEN ((OLD.revision, OLD.interval_minutes, OLD.offset_minutes, OLD.enabled)
        IS DISTINCT FROM (NEW.revision, NEW.interval_minutes, NEW.offset_minutes, NEW.enabled))
    EXECUTE FUNCTION engine_schedules_stamp_valid_since();

-- +goose StatementBegin
CREATE FUNCTION schedules_require_primary_mirror() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM nodes n
        WHERE n.id = NEW.node_id AND n.primary_engine <> 'ookla'
          AND NOT EXISTS (
              SELECT 1 FROM engine_schedules e
              WHERE e.node_id = n.id AND e.engine = n.primary_engine
                AND (e.interval_minutes, e.offset_minutes, e.enabled)
                    = (NEW.interval_minutes, NEW.offset_minutes, NEW.enabled))
    ) THEN
        RAISE EXCEPTION 'schedule mirror does not match the primary engine schedule'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER schedules_primary_mirror_guard
    BEFORE UPDATE OF interval_minutes, offset_minutes, enabled ON schedules
    FOR EACH ROW EXECUTE FUNCTION schedules_require_primary_mirror();

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    -- The lock is held until the migration transaction commits. No node can switch primary after this check.
    LOCK TABLE nodes IN SHARE MODE;
    IF EXISTS (SELECT 1 FROM nodes WHERE primary_engine <> 'ookla') THEN
        RAISE EXCEPTION 'migration 41 rollback requires every node to use the ookla primary engine'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;
-- +goose StatementEnd
-- Every primary is now ookla. Recreate missing mirrors so the older binary never updates zero rows.
INSERT INTO schedules (node_id, interval_minutes, offset_minutes, enabled, revision)
SELECT e.node_id, e.interval_minutes, e.offset_minutes, e.enabled, e.revision
FROM engine_schedules e WHERE e.engine = 'ookla'
ON CONFLICT (node_id) DO NOTHING;
DROP TRIGGER schedules_primary_mirror_guard ON schedules;
DROP FUNCTION schedules_require_primary_mirror();
DROP TRIGGER engine_schedules_valid_since ON engine_schedules;
DROP FUNCTION engine_schedules_stamp_valid_since();
ALTER TABLE engine_schedules DROP COLUMN valid_since;
