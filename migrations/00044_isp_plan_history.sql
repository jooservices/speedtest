-- +goose Up
-- JOOST-252: effective-dated plan versions and node plan assignments.
-- Coverage starts at this migration. Earlier samples stay unknown. Nothing is inferred retroactively.
-- Triggers capture every writer: plan insert, edit and delete, ISP cascade, node create and edit,
-- detachment through ON DELETE SET NULL, and plan-default expected-speed propagation.
-- No foreign keys are used, so history outlives deleted plans and nodes.
CREATE TABLE isp_plan_versions (
    id bigserial PRIMARY KEY,
    plan_id uuid NOT NULL,
    isp_id uuid NOT NULL,
    name varchar(200) NOT NULL,
    advertised_down_mbps double precision NOT NULL CHECK (advertised_down_mbps > 0 AND advertised_down_mbps < 'Infinity'::float8),
    advertised_up_mbps double precision NOT NULL CHECK (advertised_up_mbps > 0 AND advertised_up_mbps < 'Infinity'::float8),
    valid_from timestamptz NOT NULL,
    valid_to timestamptz,
    change_kind text NOT NULL CHECK (change_kind IN ('baseline', 'insert', 'update')),
    closed_by text CHECK (closed_by IN ('update', 'delete')),
    txid bigint NOT NULL DEFAULT txid_current(),
    CHECK (valid_to IS NULL OR valid_to >= valid_from)
);
CREATE UNIQUE INDEX isp_plan_versions_open_uidx ON isp_plan_versions (plan_id) WHERE valid_to IS NULL;
CREATE INDEX isp_plan_versions_lookup_idx ON isp_plan_versions (plan_id, valid_from DESC, id DESC);

CREATE TABLE node_plan_assignments (
    id bigserial PRIMARY KEY,
    node_id uuid NOT NULL,
    isp_plan_id uuid,
    expected_down_mbps double precision NOT NULL,
    expected_up_mbps double precision NOT NULL,
    expected_down_isp_default boolean NOT NULL,
    expected_up_isp_default boolean NOT NULL,
    valid_from timestamptz NOT NULL,
    valid_to timestamptz,
    change_kind text NOT NULL CHECK (change_kind IN ('baseline', 'insert', 'update')),
    closed_by text CHECK (closed_by IN ('update', 'delete')),
    txid bigint NOT NULL DEFAULT txid_current(),
    CHECK (valid_to IS NULL OR valid_to >= valid_from)
);
CREATE UNIQUE INDEX node_plan_assignments_open_uidx ON node_plan_assignments (node_id) WHERE valid_to IS NULL;
CREATE INDEX node_plan_assignments_lookup_idx ON node_plan_assignments (node_id, valid_from DESC, id DESC);

-- Reason: SHARE locks block INSERT, UPDATE and DELETE but allow SELECT until commit, so no write can land between the snapshots and trigger creation and escape history.
LOCK TABLE isp_plans, nodes IN SHARE MODE;

-- The baseline is the state at migration time, effective from now() only.
INSERT INTO isp_plan_versions (plan_id, isp_id, name, advertised_down_mbps, advertised_up_mbps, valid_from, change_kind)
SELECT id, isp_id, name, advertised_down_mbps, advertised_up_mbps, now(), 'baseline' FROM isp_plans;

INSERT INTO node_plan_assignments (node_id, isp_plan_id, expected_down_mbps, expected_up_mbps,
    expected_down_isp_default, expected_up_isp_default, valid_from, change_kind)
SELECT id, isp_plan_id, expected_down_mbps, expected_up_mbps, expected_down_isp_default, expected_up_isp_default, now(), 'baseline'
FROM nodes;

-- Several edits in one transaction amend that transaction's open version in place.
-- This leaves no gap and no zero-length contract. Closing uses clock time, clamped to stay monotonic.
-- +goose StatementBegin
CREATE FUNCTION record_isp_plan_version() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    closed_at timestamptz;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        UPDATE isp_plan_versions SET isp_id = NEW.isp_id, name = NEW.name,
            advertised_down_mbps = NEW.advertised_down_mbps, advertised_up_mbps = NEW.advertised_up_mbps
        WHERE plan_id = NEW.id AND OLD.id = NEW.id AND valid_to IS NULL AND txid = txid_current();
        IF FOUND THEN
            RETURN NULL;
        END IF;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        UPDATE isp_plan_versions SET valid_to = GREATEST(clock_timestamp(), valid_from), closed_by = lower(TG_OP)
        WHERE plan_id = OLD.id AND valid_to IS NULL
        RETURNING valid_to INTO closed_at;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        INSERT INTO isp_plan_versions (plan_id, isp_id, name, advertised_down_mbps, advertised_up_mbps, valid_from, change_kind)
        VALUES (NEW.id, NEW.isp_id, NEW.name, NEW.advertised_down_mbps, NEW.advertised_up_mbps,
            COALESCE(closed_at, clock_timestamp()), lower(TG_OP));
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION record_node_plan_assignment() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    closed_at timestamptz;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        UPDATE node_plan_assignments SET isp_plan_id = NEW.isp_plan_id,
            expected_down_mbps = NEW.expected_down_mbps, expected_up_mbps = NEW.expected_up_mbps,
            expected_down_isp_default = NEW.expected_down_isp_default, expected_up_isp_default = NEW.expected_up_isp_default
        WHERE node_id = NEW.id AND OLD.id = NEW.id AND valid_to IS NULL AND txid = txid_current();
        IF FOUND THEN
            RETURN NULL;
        END IF;
    END IF;
    IF TG_OP <> 'INSERT' THEN
        UPDATE node_plan_assignments SET valid_to = GREATEST(clock_timestamp(), valid_from), closed_by = lower(TG_OP)
        WHERE node_id = OLD.id AND valid_to IS NULL
        RETURNING valid_to INTO closed_at;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        INSERT INTO node_plan_assignments (node_id, isp_plan_id, expected_down_mbps, expected_up_mbps,
            expected_down_isp_default, expected_up_isp_default, valid_from, change_kind)
        VALUES (NEW.id, NEW.isp_plan_id, NEW.expected_down_mbps, NEW.expected_up_mbps,
            NEW.expected_down_isp_default, NEW.expected_up_isp_default, COALESCE(closed_at, clock_timestamp()), lower(TG_OP));
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER isp_plans_history AFTER INSERT OR DELETE ON isp_plans
    FOR EACH ROW EXECUTE FUNCTION record_isp_plan_version();
CREATE TRIGGER isp_plans_history_update AFTER UPDATE ON isp_plans
    FOR EACH ROW WHEN ((OLD.id, OLD.isp_id, OLD.name, OLD.advertised_down_mbps, OLD.advertised_up_mbps)
        IS DISTINCT FROM (NEW.id, NEW.isp_id, NEW.name, NEW.advertised_down_mbps, NEW.advertised_up_mbps))
    EXECUTE FUNCTION record_isp_plan_version();
CREATE TRIGGER nodes_plan_history AFTER INSERT OR DELETE ON nodes
    FOR EACH ROW EXECUTE FUNCTION record_node_plan_assignment();
CREATE TRIGGER nodes_plan_history_update AFTER UPDATE ON nodes
    FOR EACH ROW WHEN ((OLD.id, OLD.isp_plan_id, OLD.expected_down_mbps, OLD.expected_up_mbps, OLD.expected_down_isp_default, OLD.expected_up_isp_default)
        IS DISTINCT FROM (NEW.id, NEW.isp_plan_id, NEW.expected_down_mbps, NEW.expected_up_mbps, NEW.expected_down_isp_default, NEW.expected_up_isp_default))
    EXECUTE FUNCTION record_node_plan_assignment();

-- +goose Down
-- Dropping removes the recorded history. Reports fall back to unknown plan history.
DROP TRIGGER IF EXISTS nodes_plan_history_update ON nodes;
DROP TRIGGER IF EXISTS nodes_plan_history ON nodes;
DROP TRIGGER IF EXISTS isp_plans_history_update ON isp_plans;
DROP TRIGGER IF EXISTS isp_plans_history ON isp_plans;
DROP FUNCTION IF EXISTS record_node_plan_assignment();
DROP FUNCTION IF EXISTS record_isp_plan_version();
DROP TABLE IF EXISTS node_plan_assignments;
DROP TABLE IF EXISTS isp_plan_versions;
