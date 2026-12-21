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

func writeEngineSchedules(ctx context.Context, tx pgx.Tx, id, primary string, engines []EngineSchedule, replace bool) error {
	names := make([]string, 0, len(engines))
	for _, e := range engines {
		names = append(names, e.Engine)
		if err := upsertEngineSchedule(ctx, tx, id, e); err != nil {
			return err
		}
	}
	if replace {
		if _, err := tx.Exec(ctx, `DELETE FROM engine_schedules WHERE node_id=$1 AND NOT(engine=ANY($2::text[]))`, id, names); err != nil {
			return err
		}
		if !slices.Contains(names, primary) {
			primary = names[0]
			if err := switchPrimary(ctx, tx, id, primary); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(ctx, `UPDATE schedules s SET interval_minutes=e.interval_minutes,offset_minutes=e.offset_minutes,
 enabled=e.enabled,revision=s.revision+1,updated_at=now() FROM engine_schedules e
 WHERE e.node_id=s.node_id AND s.node_id=$1 AND e.engine=$2`, id, primary)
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
