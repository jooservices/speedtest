package alerts

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/agentapi"
	"github.com/jooservices/speedtest/internal/center/catalog"
)

const (
	overdueEventKey    = "test.overdue"
	onScheduleEventKey = "test.on_schedule"
)

var errOverdueIntegrity = errors.New("alerts: overdue episode integrity violation")

// openOverdueAlert records the open test.overdue activity for an episode the caller
// just inserted in tx, and stamps the episode with the event and outboxed channels.
func (s *Store) openOverdueAlert(ctx context.Context, tx pgx.Tx, node, engine, revision, kind string, due, now time.Time, grace time.Duration, settings effectiveEventSettings) error {
	if kind != "never_measured" && kind != "late" {
		return errOverdueIntegrity
	}
	minute, err := overdueDueMinute(due)
	if err != nil {
		return err
	}
	isp, err := s.overdueLatestISP(ctx, tx, node, now)
	if err != nil {
		return err
	}
	result := agentapi.Result{Engine: engine, EngineISP: isp}
	payload, err := s.overduePayload(ctx, tx, overdueEventKey, node, engine, kind, settings.Severity, result, due, due, now.Sub(due), grace)
	if err != nil {
		return err
	}
	delivery, err := s.overdueDelivery(ctx, tx, settings, nil, false)
	if err != nil {
		return err
	}
	event, _ := catalog.LookupEvent(overdueEventKey)
	detail := "Test overdue: " + kind + " due " + payload["due"]
	id, err := s.insertCatalogEventWithSettings(ctx, tx, overdueEventKey, node, event.Title, detail, "", payload, now, delivery)
	if err != nil {
		return err
	}
	// The shared path writes instant (resolved, acked) events; reopen it as active.
	if err = overdueExecOne(ctx, tx, `UPDATE alert_events SET resolved_at=NULL,acked=false
		WHERE id=$1::uuid AND node_id=$2 AND event_key=$3`, id, node, overdueEventKey); err != nil {
		return err
	}
	return overdueExecOne(ctx, tx, `UPDATE measurement_slot_episodes
		SET alert_event_id=$1::uuid,
			notified_channels=(SELECT o.channels FROM alert_notification_outbox o WHERE o.event_id=$1::uuid)
		WHERE node_id=$2 AND engine=$3 AND due_minute=$4 AND revision=$5 AND kind=$6
			AND closed_at IS NULL AND alert_event_id IS NULL`, id, node, engine, minute, revision, kind)
}

// closeOverdueAlert resolves the episode's open activity and, for recovered
// episodes, records test.on_schedule once for the recovering result.
func (s *Store) closeOverdueAlert(ctx context.Context, tx pgx.Tx, node, engine, kind, reason, eventID, resultID string, notified []string, due, opened, now time.Time, grace time.Duration) error {
	if reason != "recovered" && reason != "excused" && reason != "suppressed" {
		return errOverdueIntegrity
	}
	if err := resolveOverdueActivity(ctx, tx, node, eventID, now); err != nil {
		return err
	}
	if reason != "recovered" {
		return nil
	}
	return s.recordOnSchedule(ctx, tx, node, engine, kind, resultID, notified, due, opened, now, grace)
}

// resolveOverdueActivity resolves the episode's open test.overdue activity, if any.
func resolveOverdueActivity(ctx context.Context, tx pgx.Tx, node, eventID string, now time.Time) error {
	if eventID != "" {
		// Zero rows is fine: retention may already have removed the activity.
		if _, err := tx.Exec(ctx, `UPDATE alert_events SET resolved_at=GREATEST(ts,$2::timestamptz)
			WHERE id=$1::uuid AND node_id=$3 AND event_key=$4 AND resolved_at IS NULL`,
			eventID, now, node, overdueEventKey); err != nil {
			return err
		}
	}
	return nil
}

// recordOnSchedule records test.on_schedule once for the recovering result.
func (s *Store) recordOnSchedule(ctx context.Context, tx pgx.Tx, node, engine, kind, resultID string, notified []string, due, opened, now time.Time, grace time.Duration) error {
	if resultID == "" {
		return errOverdueIntegrity
	}
	exists, err := onScheduleRecorded(ctx, tx, node, resultID)
	if err != nil || exists {
		return err
	}
	rec, _ := catalog.LookupEvent(onScheduleEventKey)
	settings, err := resolveEventSettings(ctx, tx, onScheduleEventKey, node, rec.Severity, rec.Channels)
	if err != nil || !settings.Enabled {
		return err
	}
	result, err := loadResult(ctx, tx, resultID)
	if err != nil {
		return err
	}
	payload, err := s.overduePayload(ctx, tx, onScheduleEventKey, node, engine, kind, settings.Severity, result, due, opened, now.Sub(opened), grace)
	if err != nil {
		return err
	}
	// Only channels that actually received the overdue notice may get the recovery.
	delivery, err := s.overdueDelivery(ctx, tx, settings, notified, true)
	if err != nil {
		return err
	}
	detail := "Back on schedule after " + payload["duration"]
	_, err = s.insertCatalogEventWithSettings(ctx, tx, onScheduleEventKey, node, rec.Title, detail, resultID, payload, now, delivery)
	return err
}

// onScheduleRecorded reports whether test.on_schedule already exists for the result.
func onScheduleRecorded(ctx context.Context, tx pgx.Tx, node, resultID string) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM alert_events
		WHERE event_key=$1 AND node_id=$2 AND trigger_result_id=$3::uuid)`,
		onScheduleEventKey, node, resultID).Scan(&exists)
	return exists, err
}

func (s *Store) overduePayload(ctx context.Context, tx pgx.Tx, key, node, engine, kind, severity string, result agentapi.Result, due, since time.Time, elapsed, grace time.Duration) (map[string]string, error) {
	var name string
	var expectedDown, expectedUp float64
	if err := tx.QueryRow(ctx, `SELECT name,expected_down_mbps,expected_up_mbps FROM nodes WHERE id=$1`, node).
		Scan(&name, &expectedDown, &expectedUp); err != nil {
		return nil, err
	}
	limits, err := s.qualityLimits(ctx, tx, node, engine)
	if err != nil {
		return nil, err
	}
	zone, err := ownerTimezone(ctx, tx)
	if err != nil {
		return nil, err
	}
	url, err := s.centerURL(ctx, tx)
	if err != nil {
		return nil, err
	}
	extra := map[string]string{
		"kind":          kind,
		"engine":        engine,
		"due":           formatOwnerTime(due, zone),
		"due_at_utc":    due.UTC().Format(time.RFC3339),
		"grace_minutes": formatNum(grace.Minutes()),
		"since":         formatOwnerTime(since, zone),
		"duration":      formatDuration(elapsed),
	}
	return BuildPayload(key, name, url, severity, result, expectedDown, expectedUp, limits, extra), nil
}

// overdueLatestISP mirrors the isp_id attribution of the no-result insert path so
// ISP-scoped rules classify the alert the same way the stored event does.
func (s *Store) overdueLatestISP(ctx context.Context, tx pgx.Tx, node string, at time.Time) (*string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT r.id::text FROM results r
		WHERE r.node_id=$1 AND r.ts<=$2 AND r.isp_id IS NOT NULL ORDER BY r.ts DESC,r.id DESC LIMIT 1`, node, at).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result, err := loadResult(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	return result.EngineISP, nil
}

// overdueDelivery narrows channels to ready ones (optionally within allowed);
// with nothing deliverable it disables delivery so no outbox row is written.
func (s *Store) overdueDelivery(ctx context.Context, tx pgx.Tx, settings effectiveEventSettings, allowed []string, restrict bool) (effectiveEventSettings, error) {
	out := settings
	out.Channels = nil
	selected := settings.Channels
	if restrict {
		selected = overdueChannelsWithin(selected, allowed)
	}
	if settings.Enabled && len(selected) > 0 && s.ChannelReadiness != nil {
		ready, err := s.ChannelReadiness.ConfiguredChannels(ctx, tx, selected)
		if err != nil {
			return effectiveEventSettings{}, err
		}
		out.Channels = ready
	}
	out.Enabled = settings.Enabled && len(out.Channels) > 0
	return out, nil
}

func overdueChannelsWithin(selected, allowed []string) []string {
	out := make([]string, 0, len(selected))
	for _, channel := range selected {
		for _, permitted := range allowed {
			if channel == permitted {
				out = append(out, channel)
				break
			}
		}
	}
	return out
}

func overdueDueMinute(due time.Time) (int64, error) {
	sec := due.Unix()
	if due.Nanosecond() != 0 || sec <= 0 || sec%60 != 0 {
		return 0, errOverdueIntegrity
	}
	return sec / 60, nil
}

func overdueExecOne(ctx context.Context, tx pgx.Tx, query string, args ...any) error {
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errOverdueIntegrity
	}
	return nil
}
