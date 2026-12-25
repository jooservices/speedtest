-- JOOST-219: measurement slot history, skip evidence, slot-tagged results and overdue episodes.
--
-- engine_schedules.valid_since is overwritten on every change, so reconciliation needs its own
-- history. Each node+engine gets immutable half-open segments [effective_from, effective_to).
-- A segment captures what the agent was told for that engine: the engine schedule revision, the
-- effective config revision string exactly as agentapi.Config builds it
-- (nodes.config_revision || '.' || sum(engine_schedules.revision) for the node), interval, offset,
-- the schedule and node enabled flags, and quietStart/quietEnd/timezone from settings.
--
-- History starts at migration time. Older history is unknown and is not reconstructed. Backfilled
-- segments start unconfirmed. Slots before a segment's first_confirmed_at are not eligible:
-- heartbeat code sets it once, on the current segment, when the agent acks that config_revision.
--
-- This migration does not modify nodes, existing engine schedules, settings or result data, and
-- it creates no agent traffic or config change.
--
-- Lock assumptions:
-- * Segments change only through measurement_slots_sync(node). It first takes FOR NO KEY UPDATE on
--   the node row, which serialises concurrent schedule and node changes for one node. It does not
--   block result inserts, because their FK check takes only KEY SHARE. Heartbeat updates of
--   nodes.last_seen_at for that node wait until the changing transaction commits.
-- * A multi-row engine_schedules statement syncs each affected node once, in node_id order. The
--   settings store's fleet-wide revision bump on a quiet-hours or timezone change is one example.
--   Cost is O(affected nodes x engines per node) per statement, and two such statements lock nodes
--   in the same order. A transaction that updates a node and then its engine rows can still
--   deadlock with a concurrent fleet-wide bump. PostgreSQL aborts one of them, and the writer retries.
-- * The sync also locks the node's current segments, so a concurrent heartbeat confirmation is seen
--   before the transition boundary is computed.
-- * There is deliberately no settings trigger. The settings store bumps every engine revision in
--   the same transaction when quiet hours or the timezone change, which drives the sync. The sync
--   then reads the new settings values.
-- * During this migration, CREATE TRIGGER takes SHARE ROW EXCLUSIVE on nodes and engine_schedules
--   before the backfill. No schedule change can therefore fall between the backfill and trigger
--   activation. ALTER TABLE results holds ACCESS EXCLUSIVE until commit. The new columns are
--   catalogue-only and there is no rewrite. The CHECKs are NOT VALID because every existing row has
--   NULL slot columns and satisfies them, so only the partial index build scans results.
-- * No overlap per node+engine follows from the node-lock serialisation. A constraint trigger also
--   checks each inserted or closed segment against its two neighbours by primary key, after locking
--   the same node row, so direct writes cannot create overlaps either. No extension is needed.

-- +goose Up

CREATE TABLE measurement_slot_segments (
    node_id uuid NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    engine text NOT NULL CHECK (engine IN ('ookla','librespeed')),
    schedule_revision bigint NOT NULL CHECK (schedule_revision > 0),
    config_revision text NOT NULL CHECK (config_revision ~ '^(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$'),
    interval_minutes integer NOT NULL CHECK (interval_minutes BETWEEN 5 AND 1440),
    offset_minutes integer NOT NULL CHECK (offset_minutes >= 0 AND offset_minutes < interval_minutes),
    schedule_enabled boolean NOT NULL,
    node_enabled boolean NOT NULL,
    quiet_start text NOT NULL,
    quiet_end text NOT NULL,
    timezone text NOT NULL,
    effective_from timestamptz NOT NULL,
    effective_to timestamptz,
    first_confirmed_at timestamptz, -- Set once by heartbeat code on a matching revision ack.
    PRIMARY KEY (node_id, engine, effective_from),
    CHECK (effective_to IS NULL OR effective_to > effective_from),
    CHECK (first_confirmed_at IS NULL OR (first_confirmed_at >= effective_from
        AND (effective_to IS NULL OR first_confirmed_at < effective_to)))
);
-- At most one current segment per node+engine. This is also the heartbeat ack lookup path.
CREATE UNIQUE INDEX measurement_slot_segments_current_idx
    ON measurement_slot_segments (node_id, engine) WHERE effective_to IS NULL;

-- Segments are immutable. The only allowed changes are closing the current segment once, and
-- setting first_confirmed_at once while the segment is still current.
-- +goose StatementBegin
CREATE FUNCTION measurement_slot_segments_guard() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF to_jsonb(NEW) - 'effective_to' - 'first_confirmed_at' IS DISTINCT FROM to_jsonb(OLD) - 'effective_to' - 'first_confirmed_at'
        OR (OLD.effective_to IS NOT NULL AND NEW.effective_to IS DISTINCT FROM OLD.effective_to)
        OR (NEW.first_confirmed_at IS DISTINCT FROM OLD.first_confirmed_at
            AND (OLD.first_confirmed_at IS NOT NULL OR OLD.effective_to IS NOT NULL)) THEN
        RAISE EXCEPTION 'measurement slot segment %/% from % is immutable', OLD.node_id, OLD.engine, OLD.effective_from
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER measurement_slot_segments_guard
    BEFORE UPDATE ON measurement_slot_segments FOR EACH ROW
    EXECUTE FUNCTION measurement_slot_segments_guard();

-- No overlap per node+engine. The existing history is non-overlapping, so under the node lock it is
-- enough to check the immediate predecessor and successor, each one primary key lookup.
-- +goose StatementBegin
CREATE FUNCTION measurement_slot_segments_no_overlap() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM nodes WHERE id = NEW.node_id FOR NO KEY UPDATE;
    IF EXISTS (
        SELECT 1 FROM (
            SELECT p.effective_to FROM measurement_slot_segments p
            WHERE p.node_id = NEW.node_id AND p.engine = NEW.engine AND p.effective_from < NEW.effective_from
            ORDER BY p.effective_from DESC LIMIT 1) p
        WHERE p.effective_to IS NULL OR p.effective_to > NEW.effective_from)
    OR EXISTS (
        SELECT 1 FROM (
            SELECT n.effective_from FROM measurement_slot_segments n
            WHERE n.node_id = NEW.node_id AND n.engine = NEW.engine AND n.effective_from > NEW.effective_from
            ORDER BY n.effective_from LIMIT 1) n
        WHERE NEW.effective_to IS NULL OR n.effective_from < NEW.effective_to) THEN
        RAISE EXCEPTION 'measurement slot segment %/% from % overlaps its history', NEW.node_id, NEW.engine, NEW.effective_from
            USING ERRCODE = 'exclusion_violation';
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

-- Fires on insert and on closing only, so heartbeat confirmations do not take the node lock here.
CREATE CONSTRAINT TRIGGER measurement_slot_segments_no_overlap
    AFTER INSERT OR UPDATE OF effective_to ON measurement_slot_segments FOR EACH ROW
    EXECUTE FUNCTION measurement_slot_segments_no_overlap();

-- What the agent of one node is currently told, per engine. The revision and the quiet-hour
-- defaults mirror agentapi.Config: quietStart/quietEnd default to '' and timezone to 'UTC'.
-- +goose StatementBegin
CREATE FUNCTION measurement_slot_snapshot(p_node uuid)
RETURNS TABLE (engine text, schedule_revision bigint, config_revision text, interval_minutes integer,
    offset_minutes integer, schedule_enabled boolean, node_enabled boolean, quiet_start text, quiet_end text, timezone text)
LANGUAGE sql STABLE AS $$
    SELECT e.engine, e.revision,
        n.config_revision::text || '.' || (sum(e.revision) OVER ())::text,
        e.interval_minutes, e.offset_minutes, e.enabled, n.enabled,
        COALESCE((SELECT st.value #>> '{}' FROM settings st WHERE st.key = 'quietStart' AND st.value IS NOT NULL), ''),
        COALESCE((SELECT st.value #>> '{}' FROM settings st WHERE st.key = 'quietEnd' AND st.value IS NOT NULL), ''),
        COALESCE((SELECT st.value #>> '{}' FROM settings st WHERE st.key = 'timezone' AND st.value IS NOT NULL), 'UTC')
    FROM nodes n JOIN engine_schedules e ON e.node_id = n.id
    WHERE n.id = p_node
$$;
-- +goose StatementEnd

-- Bring one node's current segments in line with its snapshot. Because the config revision
-- includes the sum of all engine revisions, a change to any one engine re-segments every engine
-- of the node. An unchanged engine keeps its segment. An engine whose schedule row was deleted
-- has its current segment closed. After locking the node and its current segments, one boundary is
-- computed: clock_timestamp(), raised past the latest segment's start, end and confirmation for
-- each engine. Every segment closed or opened by this call uses it, so there is no gap, and several
-- changes in one transaction stay monotonic even if the clock steps back. An equal snapshot writes
-- nothing.
-- +goose StatementBegin
CREATE FUNCTION measurement_slots_sync(p_node uuid) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    v_at timestamptz;
BEGIN
    PERFORM 1 FROM nodes WHERE id = p_node FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RETURN; -- The node is being deleted. Its segments go with ON DELETE CASCADE.
    END IF;
    PERFORM 1 FROM measurement_slot_segments WHERE node_id = p_node AND effective_to IS NULL FOR NO KEY UPDATE;

    -- Engines as in the CHECK constraints. One index lookup per engine, not a history scan.
    SELECT GREATEST(clock_timestamp(), max(GREATEST(l.effective_from + interval '1 microsecond',
            l.effective_to, l.first_confirmed_at + interval '1 microsecond')))
    INTO v_at
    FROM (VALUES ('ookla'), ('librespeed')) e(engine)
    CROSS JOIN LATERAL (
        SELECT s.effective_from, s.effective_to, s.first_confirmed_at FROM measurement_slot_segments s
        WHERE s.node_id = p_node AND s.engine = e.engine
        ORDER BY s.effective_from DESC LIMIT 1) l;

    UPDATE measurement_slot_segments s
    SET effective_to = v_at
    WHERE s.node_id = p_node AND s.effective_to IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM measurement_slot_snapshot(p_node) x
          WHERE x.engine = s.engine
            AND (x.schedule_revision, x.config_revision, x.interval_minutes, x.offset_minutes, x.schedule_enabled,
                 x.node_enabled, x.quiet_start, x.quiet_end, x.timezone)
              = (s.schedule_revision, s.config_revision, s.interval_minutes, s.offset_minutes, s.schedule_enabled,
                 s.node_enabled, s.quiet_start, s.quiet_end, s.timezone));

    INSERT INTO measurement_slot_segments (node_id, engine, schedule_revision, config_revision, interval_minutes,
        offset_minutes, schedule_enabled, node_enabled, quiet_start, quiet_end, timezone, effective_from)
    SELECT p_node, x.engine, x.schedule_revision, x.config_revision, x.interval_minutes, x.offset_minutes,
        x.schedule_enabled, x.node_enabled, x.quiet_start, x.quiet_end, x.timezone,
        v_at
    FROM measurement_slot_snapshot(p_node) x
    WHERE NOT EXISTS (
        SELECT 1 FROM measurement_slot_segments c
        WHERE c.node_id = p_node AND c.engine = x.engine AND c.effective_to IS NULL);
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION measurement_slots_node_changed() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM measurement_slots_sync(NEW.id);
    RETURN NULL;
END
$$;
-- +goose StatementEnd

-- Row level with a WHEN filter, so heartbeat last_seen_at updates cost nothing extra.
CREATE TRIGGER nodes_measurement_slots
    AFTER UPDATE OF enabled, config_revision ON nodes FOR EACH ROW
    WHEN ((OLD.enabled, OLD.config_revision) IS DISTINCT FROM (NEW.enabled, NEW.config_revision))
    EXECUTE FUNCTION measurement_slots_node_changed();

-- Statement level with transition tables. Each affected node is synced once per statement, so
-- a statement touching several engines of one node yields one new snapshot, not intermediate ones.
-- +goose StatementBegin
CREATE FUNCTION measurement_slots_engines_changed() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM measurement_slots_sync(c.node_id) FROM (SELECT DISTINCT node_id FROM new_rows ORDER BY node_id) c;
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM measurement_slots_sync(c.node_id) FROM (SELECT DISTINCT node_id FROM old_rows ORDER BY node_id) c;
    ELSE
        PERFORM measurement_slots_sync(c.node_id)
        FROM (SELECT node_id FROM new_rows UNION SELECT node_id FROM old_rows ORDER BY node_id) c;
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER engine_schedules_measurement_slots_insert
    AFTER INSERT ON engine_schedules REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION measurement_slots_engines_changed();
CREATE TRIGGER engine_schedules_measurement_slots_update
    AFTER UPDATE ON engine_schedules REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION measurement_slots_engines_changed();
CREATE TRIGGER engine_schedules_measurement_slots_delete
    AFTER DELETE ON engine_schedules REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION measurement_slots_engines_changed();

-- Backfill one current, unconfirmed segment per existing engine schedule, starting now. This reads
-- only and does not rewrite nodes. It runs after the triggers exist, so it holds their locks.
SELECT measurement_slots_sync(id) FROM nodes ORDER BY id;

-- Agent-reported skipped minutes (inclusive range). Rows are immutable. The key makes a replayed
-- heartbeat batch idempotent with INSERT ... ON CONFLICT DO NOTHING. 4223371679 is the last UTC
-- minute of year 9999, matching slotevidence.maxMinute.
CREATE TABLE measurement_slot_skips (
    node_id uuid NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    engine text NOT NULL CHECK (engine IN ('ookla','librespeed')),
    revision text NOT NULL CHECK (revision ~ '^(0|[1-9][0-9]{0,18})[.](0|[1-9][0-9]{0,18})$'),
    from_minute bigint NOT NULL CHECK (from_minute BETWEEN 1 AND 4223371679),
    through_minute bigint NOT NULL CHECK (through_minute BETWEEN 1 AND 4223371679),
    received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (node_id, engine, revision, from_minute, through_minute),
    CHECK (through_minute >= from_minute)
);

-- +goose StatementBegin
CREATE FUNCTION measurement_slot_skips_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'measurement slot skips are immutable' USING ERRCODE = 'integrity_constraint_violation';
END
$$;
-- +goose StatementEnd

CREATE TRIGGER measurement_slot_skips_immutable
    BEFORE UPDATE ON measurement_slot_skips FOR EACH ROW
    EXECUTE FUNCTION measurement_slot_skips_immutable();

-- Slot tagging on results is set only by new ingest. Existing rows stay NULL, with no guessed
-- slot or receive time. A manual result never claims a slot. A retry may claim the same slot
-- again, so there is no uniqueness here. Reconciliation counts a slot once.
ALTER TABLE results
    ADD COLUMN slot_revision text,
    ADD COLUMN slot_minute bigint,
    ADD COLUMN received_at timestamptz,
    ADD CONSTRAINT results_slot_pair_check CHECK ((slot_revision IS NULL) = (slot_minute IS NULL)) NOT VALID,
    ADD CONSTRAINT results_slot_manual_check CHECK (slot_minute IS NULL OR manual IS FALSE) NOT VALID,
    ADD CONSTRAINT results_slot_received_check CHECK (slot_minute IS NULL OR received_at IS NOT NULL) NOT VALID,
    ADD CONSTRAINT results_slot_bounds_check CHECK (slot_minute IS NULL OR (slot_minute BETWEEN 1 AND 4223371679
        AND slot_revision IS NOT NULL
        AND slot_revision ~ '^(0|[1-9][0-9]{0,18})[.](0|[1-9][0-9]{0,18})$')) NOT VALID;
-- Batch read of one node+engine window by slot minute.
CREATE INDEX results_slot_idx ON results (node_id, engine, slot_minute)
    INCLUDE (slot_revision, status, received_at, id) WHERE slot_minute IS NOT NULL;

-- Overdue episodes. The key deduplicates the exact episode across restarts, also after close. The
-- partial index allows one open episode per node+engine. recovery_result_id and alert_event_id have
-- no FK, so retention never rewrites or deletes episode history. alert_event_id and
-- notified_channels stay NULL until the alerting layer stamps them inside its transaction.
-- closed_at is set iff closed_reason is; recovery_result_id is set iff the reason is 'recovered'.
CREATE TABLE measurement_slot_episodes (
    node_id uuid NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    engine text NOT NULL CHECK (engine IN ('ookla','librespeed')),
    due_minute bigint NOT NULL CHECK (due_minute BETWEEN 1 AND 4223371679),
    revision text NOT NULL CHECK (revision ~ '^(0|[1-9][0-9]{0,18})[.](0|[1-9][0-9]{0,18})$'),
    kind text NOT NULL CHECK (kind IN ('never_measured','late')),
    opened_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    closed_at timestamptz,
    closed_reason text CHECK (closed_reason IN ('recovered','excused','suppressed')),
    recovery_result_id uuid,
    alert_event_id uuid,
    notified_channels text[],
    PRIMARY KEY (node_id, engine, due_minute, revision),
    CHECK (closed_at IS NULL OR closed_at >= opened_at),
    CHECK ((closed_at IS NULL) = (closed_reason IS NULL)),
    CHECK ((recovery_result_id IS NOT NULL) = (closed_reason IS NOT DISTINCT FROM 'recovered'))
);
CREATE UNIQUE INDEX measurement_slot_episodes_open_idx
    ON measurement_slot_episodes (node_id, engine) WHERE closed_at IS NULL;

-- +goose Down
DROP INDEX measurement_slot_episodes_open_idx;
DROP TABLE measurement_slot_episodes;

DROP INDEX results_slot_idx;
ALTER TABLE results
    DROP CONSTRAINT results_slot_bounds_check,
    DROP CONSTRAINT results_slot_received_check,
    DROP CONSTRAINT results_slot_manual_check,
    DROP CONSTRAINT results_slot_pair_check,
    DROP COLUMN received_at,
    DROP COLUMN slot_minute,
    DROP COLUMN slot_revision;

DROP TRIGGER measurement_slot_skips_immutable ON measurement_slot_skips;
DROP TABLE measurement_slot_skips;
DROP FUNCTION measurement_slot_skips_immutable();

DROP TRIGGER engine_schedules_measurement_slots_delete ON engine_schedules;
DROP TRIGGER engine_schedules_measurement_slots_update ON engine_schedules;
DROP TRIGGER engine_schedules_measurement_slots_insert ON engine_schedules;
DROP TRIGGER nodes_measurement_slots ON nodes;
DROP FUNCTION measurement_slots_engines_changed();
DROP FUNCTION measurement_slots_node_changed();
DROP FUNCTION measurement_slots_sync(uuid);
DROP FUNCTION measurement_slot_snapshot(uuid);

DROP TRIGGER measurement_slot_segments_no_overlap ON measurement_slot_segments;
DROP TRIGGER measurement_slot_segments_guard ON measurement_slot_segments;
DROP INDEX measurement_slot_segments_current_idx;
DROP TABLE measurement_slot_segments;
DROP FUNCTION measurement_slot_segments_no_overlap();
DROP FUNCTION measurement_slot_segments_guard();
