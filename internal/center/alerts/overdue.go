package alerts

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jooservices/speedtest/internal/center/catalog"
	"github.com/jooservices/speedtest/internal/center/schedules"
)

// EvaluateSlotOverdue opens, recovers, excuses and suppresses scheduled-slot overdue episodes in one
// transaction. Only the latest due slot D whose grace expired is considered, so restarts and long outages
// never open an old slot. When the event is disabled it only closes open episodes silently.
func (s *Store) EvaluateSlotOverdue(ctx context.Context) error {
	tx, err := s.beginEvaluation(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	settings, err := resolveEventSettings(ctx, tx, overdueEventKey, "", "", nil)
	if err != nil {
		return err
	}
	now, grace := s.now(), overdueGrace(settings)
	if err := s.suppressOpenEpisodes(ctx, tx, now, grace, !settings.Enabled); err != nil {
		return err
	}
	if settings.Enabled {
		err = s.evaluateSlotFleet(ctx, tx, settings, now, grace)
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// overdueGrace returns the configured whole-minute grace, falling back to the catalog default when out of range.
func overdueGrace(settings effectiveEventSettings) time.Duration {
	minutes := settings.Thresholds[catalog.OverdueGraceKey]
	if !(minutes >= catalog.OverdueGraceMin && minutes <= catalog.OverdueGraceMax) {
		minutes = catalog.OverdueGraceDefault
	}
	return time.Duration(int64(minutes)) * time.Minute
}

func minuteTime(m int64) time.Time { return time.Unix(m*60, 0).UTC() }

func (s *Store) suppressOpenEpisodes(ctx context.Context, tx pgx.Tx, now time.Time, grace time.Duration, all bool) error {
	episodes, err := suppressEpisodes(ctx, tx, now, all)
	if err != nil {
		return err
	}
	for _, ep := range episodes {
		if err = s.closeEpisodeEffects(ctx, tx, ep, "suppressed", "", now, grace); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) closeEpisodeEffects(ctx context.Context, tx pgx.Tx, ep closedEpisode, reason, resultID string, now time.Time, grace time.Duration) error {
	return s.closeOverdueAlert(ctx, tx, ep.node, ep.engine, ep.kind, reason, ep.eventID, resultID, ep.notified,
		minuteTime(ep.due), ep.opened, now, grace)
}

// evaluateSlotFleet reads the fleet once, closes episodes in state-machine order, then opens new ones.
func (s *Store) evaluateSlotFleet(ctx context.Context, tx pgx.Tx, settings effectiveEventSettings, now time.Time, grace time.Duration) error {
	rows, err := loadSlotRows(ctx, tx, now, grace)
	if err != nil {
		return err
	}
	off, err := loadOverdueNodeOffs(ctx, tx, rows)
	if err != nil {
		return err
	}
	var cands []slotCandidate
	for i := range rows {
		row := &rows[i]
		row.nodeOn = !off[row.node]
		s.resolveDue(ctx, row, now, grace)
		stillOpen, err := s.settleEpisode(ctx, tx, row, now, grace)
		if err != nil {
			return err
		}
		if c, ok := row.candidate(); ok && !stillOpen {
			cands = append(cands, c)
		}
	}
	return s.openEpisodes(ctx, tx, cands, settings, now, grace)
}

// resolveDue sets D, the latest slot of the current segment with D*60 <= now-grace, and whether it is quiet.
// The window is clipped to one interval so the schedules package yields at most a couple of slots.
func (s *Store) resolveDue(ctx context.Context, row *slotRow, now time.Time, grace time.Duration) {
	cutoff := now.Add(-grace)
	from := cutoff.Add(-time.Duration(row.interval) * time.Minute)
	if from.Before(row.from) {
		from = row.from
	}
	to := time.Unix(cutoff.Unix()+1, 0)
	if !from.Before(to) {
		return
	}
	seg := schedules.Segment{Slot: schedules.Slot{Interval: row.interval, Offset: row.offset},
		Quiet: schedules.Quiet{Start: row.quietStart, End: row.quietEnd, Timezone: row.tz}, From: from, To: to}
	err := schedules.Reconcile(seg, now, grace, nil, func(due time.Time, state schedules.SlotState) error {
		row.due, row.hasDue, row.quiet = due.Unix()/60, true, state == schedules.ExplainedExclusion
		return nil
	})
	if err != nil {
		row.hasDue = false
		s.logger().WarnContext(ctx, "slot overdue schedule invalid", "node", row.node, "engine", row.engine, "error", err)
	}
}

// settleEpisode applies suppressed, recovered and excused in that order and reports whether the episode stays open.
func (s *Store) settleEpisode(ctx context.Context, tx pgx.Tx, row *slotRow, now time.Time, grace time.Duration) (bool, error) {
	if row.epDue == nil {
		return false, nil
	}
	reason, resultID := "", ""
	switch {
	case !row.active || !row.nodeOn:
		reason = "suppressed"
	case row.recID != nil:
		reason, resultID = "recovered", *row.recID
	case row.excused: // a skip of the episode revision covers the episode slot, whatever D is now
		reason = "excused"
	default:
		return true, nil
	}
	ep, won, err := closeEpisode(ctx, tx, row, reason, resultID, now)
	if err != nil || !won {
		return false, err
	}
	return false, s.closeEpisodeEffects(ctx, tx, ep, reason, resultID, now, grace)
}

// candidate reports the episode to open for D: active, node enabled, not quiet and confirmed at or before D.
func (row *slotRow) candidate() (slotCandidate, bool) {
	if !row.active || !row.nodeOn || !row.hasDue || row.quiet || row.confirmed == nil ||
		minuteTime(row.due).Before(*row.confirmed) {
		return slotCandidate{}, false
	}
	kind := "late"
	if !row.measured {
		kind = "never_measured"
	}
	return slotCandidate{node: row.node, engine: row.engine, revision: row.revision, kind: kind, due: row.due}, true
}

// openEpisodes inserts all candidates atomically and raises the alert only for rows this transaction won.
//
// JOOST-219: before slotOpenSQL runs, the candidates' node rows are write-locked with SKIP LOCKED in this
// same transaction. A node whose lock is held by an in-flight result writer is dropped for this pass, so the
// evaluator never opens an episode against an on-time result it cannot see yet. The node is retried on the
// next evaluation. slotOpenSQL itself is unchanged and, running as a later READ COMMITTED statement,
// revalidates eligible results with a fresh snapshot after the locks are held.
func (s *Store) openEpisodes(ctx context.Context, tx pgx.Tx, cands []slotCandidate, settings effectiveEventSettings, now time.Time, grace time.Duration) error {
	if len(cands) == 0 {
		return nil
	}
	cands, err := lockSlotCandidates(ctx, tx, cands)
	if err != nil {
		return err
	}
	if len(cands) == 0 {
		return nil
	}
	opened, err := insertEpisodes(ctx, tx, cands, now)
	if err != nil {
		return err
	}
	for _, c := range opened {
		if err = s.openOverdueAlert(ctx, tx, c.node, c.engine, c.revision, c.kind, minuteTime(c.due), now, grace, settings); err != nil {
			return err
		}
	}
	return nil
}

// slotNodeLockSQL takes the existing node write lock (FOR NO KEY UPDATE, the lock result writers hold)
// for every candidate node in one batched statement. ORDER BY nodes.id makes the acquisition order
// deterministic, and SKIP LOCKED means the evaluator never waits on a node a writer holds, so it cannot
// deadlock or stall behind ingestion. nodes.id is qualified because a bare "id" in ORDER BY would bind to
// the id::text output column instead.
const slotNodeLockSQL = `SELECT id::text FROM nodes WHERE id = ANY($1::text[]::uuid[])
ORDER BY nodes.id FOR NO KEY UPDATE SKIP LOCKED`

// lockSlotCandidates write-locks the candidates' nodes without waiting and returns only the candidates
// whose node lock was acquired, in their original order. The locks are held until tx ends.
func lockSlotCandidates(ctx context.Context, tx pgx.Tx, cands []slotCandidate) ([]slotCandidate, error) {
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = c.node
	}
	rows, err := tx.Query(ctx, slotNodeLockSQL, ids)
	if err != nil {
		return nil, err
	}
	locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	held := make(map[string]struct{}, len(locked))
	for _, id := range locked {
		held[id] = struct{}{}
	}
	kept := make([]slotCandidate, 0, len(cands))
	for _, c := range cands {
		if _, ok := held[c.node]; ok {
			kept = append(kept, c)
		}
	}
	return kept, nil
}
