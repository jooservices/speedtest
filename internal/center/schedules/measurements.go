package schedules

import (
	"errors"
	"time"
)

// SlotState is the single reconciliation category of one expected scheduled slot.
type SlotState string

// Slot reconciliation categories. Every expected slot in a window gets exactly one.
const (
	ReceivedSuccess     SlotState = "received_success"
	ReceivedFailure     SlotState = "received_failure"
	ExplainedExclusion  SlotState = "explained_exclusion"
	PendingGrace        SlotState = "pending_grace"
	Missing             SlotState = "missing"
	InsufficientHistory SlotState = "insufficient_history"
)

// Result is the accepted scheduled result for a slot. The zero value means none was received.
type Result uint8

// Scheduled result outcomes. A failed scheduled test is still a received result.
const (
	ResultNone Result = iota
	ResultSuccess
	ResultFailure
)

// Evidence is what the caller already knows about one due slot. It must be matched to the
// schedule revision, opt-in and engine, and must never come from a manual or duplicate result.
// The zero value means an eligible slot with no result and no observed exclusion.
type Evidence struct {
	// Result is the confirmed nonmanual scheduled result for the slot.
	Result Result
	// Excluded records an observed exclusion: paused, disabled, deferred, provider backoff or skip.
	Excluded bool
	// Unconfirmed marks a slot whose eligibility rests on legacy or incomplete history.
	Unconfirmed bool
}

// Segment is one historical schedule revision for one node and engine, already clipped to [From, To).
type Segment struct {
	Slot     Slot
	Quiet    Quiet
	From, To time.Time
}

// Reconcile classifies every expected UTC slot in the segment, in order, and passes each to yield.
// Evidence is keyed by due slot in Unix epoch minutes; a missing key is the zero Evidence. now must
// not precede the segment end and grace must be positive. Work is bounded by the segment itself.
func Reconcile(seg Segment, now time.Time, grace time.Duration, evidence map[int64]Evidence, yield func(due time.Time, state SlotState) error) error {
	if err := validateReconcile(seg, now, grace, yield); err != nil {
		return err
	}
	iv := int64(seg.Slot.Interval)
	m := first(seg.Slot, seg.From.Add(-time.Minute))
	if time.Unix(m*60, 0).Before(seg.From) {
		m += iv
	}
	for ; ; m += iv {
		due := time.Unix(m*60, 0).UTC()
		if !due.Before(seg.To) {
			return nil
		}
		e := evidence[m]
		if e.Result > ResultFailure {
			return errors.New("evidence has an unknown result")
		}
		if err := yield(due, classify(e, seg.Quiet.Contains(due), due, now, grace)); err != nil {
			return err
		}
	}
}

func validateReconcile(seg Segment, now time.Time, grace time.Duration, yield func(time.Time, SlotState) error) error {
	if err := seg.Slot.Validate(); err != nil {
		return err
	}
	if err := seg.Quiet.Validate(); err != nil {
		return err
	}
	switch {
	case !seg.From.Before(seg.To):
		return errors.New("segment start must be before its end")
	case now.Before(seg.To):
		return errors.New("now must not be before the segment end")
	case grace <= 0:
		return errors.New("grace must be positive")
	case yield == nil:
		return errors.New("yield is required")
	}
	return nil
}

// classify applies the precedence: confirmed result, observed exclusion or quiet hours,
// unconfirmed eligibility, pending before the grace deadline, then missing.
func classify(e Evidence, quiet bool, due, now time.Time, grace time.Duration) SlotState {
	switch {
	case e.Result == ResultSuccess:
		return ReceivedSuccess
	case e.Result == ResultFailure:
		return ReceivedFailure
	case e.Excluded || quiet:
		return ExplainedExclusion
	case e.Unconfirmed:
		return InsufficientHistory
	case now.Before(due.Add(grace)):
		return PendingGrace
	}
	return Missing
}
