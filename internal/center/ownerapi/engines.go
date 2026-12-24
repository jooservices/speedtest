package ownerapi

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/jooservices/speedtest/internal/center/schedules"
	"github.com/jooservices/speedtest/internal/shared/enginecap"
)

// EngineSchedule is the independently configurable schedule of one installed engine.
type EngineSchedule struct {
	Engine   string `json:"engine"`
	Interval int    `json:"interval"`
	Offset   int    `json:"offset"`
	Enabled  bool   `json:"enabled"`
}

// ErrEngineUnavailable includes unsupported names and capabilities absent from the last heartbeat.
var ErrEngineUnavailable = fmt.Errorf("%w: select an installed fleet engine", ErrInvalid)

// Only an explicit replacement omitting the primary can change it. Preserve
// per-engine pins, including older primary pins held only in nodes.server_id.
// A catalog row without a pin receives the legacy pin. Existing pins, servers
// and refreshed_at are never overwritten.
func switchPrimary(ctx context.Context, tx pgx.Tx, id, primary string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO node_engine_servers(node_id,engine,pinned_server_id)
 SELECT id,primary_engine,server_id FROM nodes WHERE id=$1 AND server_id IS NOT NULL
 ON CONFLICT(node_id,engine) DO UPDATE SET pinned_server_id=EXCLUDED.pinned_server_id
 WHERE node_engine_servers.pinned_server_id IS NULL`, id); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE nodes SET primary_engine=$2,
 server_id=(SELECT pinned_server_id FROM node_engine_servers WHERE node_id=$1 AND engine=$2),
 config_revision=config_revision+1,updated_at=now() WHERE id=$1`, id, primary)
	return err
}

// upsertEngineSchedule writes one engine schedule. It selects from the nodes row
// rather than the legacy schedules mirror, so a missing mirror cannot turn the
// write into a silent no-op. A new or re-added engine starts past both the
// legacy revision and the highest current engine revision. A missing node is
// reported as ErrNotFound.
func upsertEngineSchedule(ctx context.Context, tx pgx.Tx, id string, e EngineSchedule) error {
	tag, err := tx.Exec(ctx, `INSERT INTO engine_schedules(node_id,engine,interval_minutes,offset_minutes,enabled,revision)
 SELECT n.id,$2,$3,$4,$5,GREATEST(
 COALESCE((SELECT s.revision FROM schedules s WHERE s.node_id=n.id),0),
 COALESCE((SELECT max(es.revision) FROM engine_schedules es WHERE es.node_id=n.id),0))+1
 FROM nodes n WHERE n.id=$1
 ON CONFLICT(node_id,engine) DO UPDATE SET interval_minutes=$3,offset_minutes=$4,enabled=$5,revision=engine_schedules.revision+1`, id, e.Engine, e.Interval, e.Offset, e.Enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// writeEngineSchedules writes the engine rows and, for a replacement, removes
// omitted engines and switches a dropped primary. It does not sync the legacy
// mirror. editSchedule syncs it once, after budget reconciliation.
func writeEngineSchedules(ctx context.Context, tx pgx.Tx, id, primary string, engines []EngineSchedule, replace bool) error {
	names := make([]string, 0, len(engines))
	for _, e := range engines {
		names = append(names, e.Engine)
		if err := upsertEngineSchedule(ctx, tx, id, e); err != nil {
			return err
		}
	}
	if replace {
		removed, err := tx.Exec(ctx, `DELETE FROM engine_schedules WHERE node_id=$1 AND NOT(engine=ANY($2::text[]))`, id, names)
		if err != nil {
			return err
		}
		if !slices.Contains(names, primary) {
			return switchPrimary(ctx, tx, id, names[0])
		}
		if removed.RowsAffected() > 0 {
			// Deleting a schedule can lower the sum used to identify a confirmed configuration.
			_, err = tx.Exec(ctx, `UPDATE nodes SET config_revision=config_revision+1,updated_at=now() WHERE id=$1`, id)
			return err
		}
	}
	return nil
}

// advanceCanonicalSQL moves a primary engine schedule past its legacy mirror
// when the mirror revision is ahead, or is equal while the tuple differs.
// Both rows then share one canonical revision that never moves backwards, and
// an equal revision always means an equal tuple.
const advanceCanonicalSQL = `UPDATE engine_schedules e SET revision=s.revision+1
 FROM nodes n, schedules s
 WHERE n.id=e.node_id AND n.primary_engine=e.engine AND s.node_id=e.node_id AND e.node_id=COALESCE($1,e.node_id)
 AND (e.revision<s.revision OR (e.revision=s.revision AND
 (e.interval_minutes,e.offset_minutes,e.enabled) IS DISTINCT FROM (s.interval_minutes,s.offset_minutes,s.enabled)))`

// upsertMirrorSQL copies the complete primary tuple and its revision into the
// legacy mirror. It creates a missing mirror and skips rows that are unchanged.
const upsertMirrorSQL = `INSERT INTO schedules AS s(node_id,interval_minutes,offset_minutes,enabled,revision,updated_at)
 SELECT e.node_id,e.interval_minutes,e.offset_minutes,e.enabled,e.revision,now()
 FROM engine_schedules e JOIN nodes n ON n.id=e.node_id AND n.primary_engine=e.engine
 WHERE e.node_id=COALESCE($1,e.node_id)
 ON CONFLICT(node_id) DO UPDATE SET interval_minutes=EXCLUDED.interval_minutes,offset_minutes=EXCLUDED.offset_minutes,
 enabled=EXCLUDED.enabled,revision=EXCLUDED.revision,updated_at=now()
 WHERE (s.interval_minutes,s.offset_minutes,s.enabled,s.revision)
 IS DISTINCT FROM (EXCLUDED.interval_minutes,EXCLUDED.offset_minutes,EXCLUDED.enabled,EXCLUDED.revision)`

// syncMirrors aligns the legacy schedules mirror with each primary engine
// schedule, so the mirror guard always sees a matching tuple. A nil node syncs
// every node. Explicit edits already advance every written engine row, so the
// ETag moves without forcing the canonical revision.
func syncMirrors(ctx context.Context, tx pgx.Tx, node *string) error {
	if _, err := tx.Exec(ctx, advanceCanonicalSQL, node); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, upsertMirrorSQL, node)
	return err
}

// advanceFleetSQL advances every engine schedule revision. A primary row also
// moves past its legacy mirror, so its new revision exceeds both old values.
const advanceFleetSQL = `UPDATE engine_schedules e SET revision=GREATEST(e.revision,COALESCE(
 (SELECT s.revision FROM schedules s JOIN nodes n ON n.id=s.node_id WHERE s.node_id=e.node_id AND n.primary_engine=e.engine),0))+1`

// advanceFleet moves the configuration revision of every engine schedule and
// mirror in one pass each. After advanceFleetSQL no primary revision is at or
// below its mirror, so the advance step of syncMirrors would match no row and
// only the mirror copy is run. Both revisions strictly increase and end equal.
func advanceFleet(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, advanceFleetSQL); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, upsertMirrorSQL, nil)
	return err
}

func scheduleInput(in ScheduleInput, primary string, installed []string) ([]EngineSchedule, error) {
	if in.Engines != nil {
		for _, e := range in.Engines {
			if !slices.Contains(installed, e.Engine) {
				return nil, ErrEngineUnavailable
			}
		}
		return in.Engines, nil
	}
	if in.Enabled && !slices.Contains(installed, primary) {
		return nil, ErrEngineUnavailable
	}
	return []EngineSchedule{{Engine: primary, Interval: in.Interval, Offset: schedules.Clamp(in.Interval, in.Offset).Offset, Enabled: in.Enabled}}, nil
}

func validateEngines(engines []EngineSchedule) error {
	if len(engines) < 1 || len(engines) > len(enginecap.FleetNames()) {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for i := range engines {
		e := &engines[i]
		if !enginecap.Fleet(e.Engine) {
			return ErrEngineUnavailable
		}
		if seen[e.Engine] {
			return ErrInvalid
		}
		seen[e.Engine] = true
		if e.Interval == 0 {
			e.Interval = schedules.DefaultInterval
		}
		if e.Interval < schedules.MinInterval || e.Interval > schedules.MaxInterval || e.Offset < 0 || e.Offset >= schedules.MaxInterval {
			return ErrInvalid
		}
		e.Offset = schedules.Clamp(e.Interval, e.Offset).Offset
	}
	return nil
}
