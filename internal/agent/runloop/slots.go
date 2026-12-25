package runloop

import (
	"context"
	"time"

	"github.com/jooservices/speedtest/internal/agent/control"
	"github.com/jooservices/speedtest/internal/agent/report"
	"github.com/jooservices/speedtest/internal/agent/sched"
	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

var (
	_ sched.SlotRunner  = (*Loop)(nil)
	_ sched.SlotSkipper = (*Loop)(nil)
)

// RunSlot measures one opted-in scheduled slot and attaches its evidence.
func (l *Loop) RunSlot(ctx context.Context, sch sched.Schedule, slot time.Time) error {
	l.measurementMu.Lock()
	defer l.measurementMu.Unlock()
	ev := slotevidence.Slot{Revision: sch.Revision, Minute: unixMinute(slot)}
	cfg, engineName, start, err := l.admitSlot(sch.Engine, ev)
	if !start {
		return err
	}
	return l.measureEngineLocked(ctx, "", cfg, engineName, &ev)
}

// SkipSlots records skipped minutes while slot evidence is active.
func (l *Loop) SkipSlots(sch sched.Schedule, from, through time.Time) {
	l.mu.Lock()
	active := l.revision != ""
	l.mu.Unlock()
	if active {
		l.saveSkip(sch.Engine, sch.Revision, unixMinute(from), unixMinute(through))
	}
}

// admitSlot revalidates the slot revision under the same lock as the config read.
func (l *Loop) admitSlot(name string, ev slotevidence.Slot) (measurementConfig, string, bool, error) {
	l.mu.Lock()
	if name == "" || !ev.Valid() || ev.Revision != l.revision {
		l.mu.Unlock()
		l.logger.Info("discarding stale scheduled slot", "engine", name)
		return measurementConfig{}, "", false, nil
	}
	cfg, engineName, start, err := l.admitLocked("", name)
	l.mu.Unlock()
	if !start && err == nil && engineName == name {
		l.saveSkip(name, ev.Revision, ev.Minute, ev.Minute)
	}
	return cfg, engineName, start, err
}

func (l *Loop) spoolSlotResult(engineName, id string, res report.Result, slot *slotevidence.Slot) (bool, error) {
	res.Slot = slot
	recorded, err := l.spoolMeasurementResult(engineName, id, res)
	if err == nil && !recorded && slot != nil {
		l.saveSkip(engineName, slot.Revision, slot.Minute, slot.Minute)
	}
	return recorded, err
}

func (l *Loop) saveSkip(engineName, revision string, from, through int64) {
	sk := slotevidence.Skip{Engine: engineName, Revision: revision, From: from, Through: through}
	if !sk.Valid() {
		return
	}
	if err := l.spool.SaveSkip(sk); err != nil {
		l.logger.Warn("slot skip could not be recorded")
	}
}

// slotEvidence snapshots the applied revision and pending skips; the returned
// ack, if any, must run only after the heartbeat succeeds.
func (l *Loop) slotEvidence() (*slotevidence.Heartbeat, func()) {
	l.mu.Lock()
	hb := &slotevidence.Heartbeat{Revision: l.revision}
	l.mu.Unlock()
	if hb.Revision == "" {
		return nil, nil
	}
	skips, seq, err := l.spool.PendingSkips()
	if err != nil {
		l.logger.Warn("pending slot skips unavailable")
		return hb, nil
	}
	if len(skips) == 0 {
		return hb, nil
	}
	hb.Skips = skips
	if !hb.Valid() {
		l.logger.Warn("pending slot skips invalid")
		hb.Skips = nil
		return hb, nil
	}
	return hb, func() {
		if err := l.spool.AckSkips(seq); err != nil {
			l.logger.Warn("slot skip acknowledgement failed")
		}
	}
}

func slotRevision(remote control.AgentConfig, inputs []control.ScheduleInput) string {
	if !remote.SlotEvidence || len(inputs) == 0 || !(slotevidence.Heartbeat{Revision: remote.Revision}).Valid() {
		return ""
	}
	return remote.Revision
}

func unixMinute(t time.Time) int64 { return t.UTC().Unix() / 60 }
