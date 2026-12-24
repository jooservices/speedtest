package schedules

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // deterministic IANA zones regardless of the host
)

// t0 is a fixed UTC midnight, aligned to every hourly and daily slot.
var t0 = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

type call struct {
	due   time.Time
	state SlotState
}

func epochMinute(t time.Time) int64 { return t.Unix() / 60 }

func mins(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }

func series(start time.Time, step time.Duration, n int) []time.Time {
	out := make([]time.Time, n)
	for i := range out {
		out[i] = start.Add(time.Duration(i) * step)
	}
	return out
}

func mustRun(t *testing.T, seg Segment, now time.Time, grace time.Duration, ev map[int64]Evidence) []call {
	t.Helper()
	var got []call
	err := Reconcile(seg, now, grace, ev, func(due time.Time, s SlotState) error {
		got = append(got, call{due, s})
		return nil
	})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	assertOrderedUTC(t, got)
	return got
}

// assertOrderedUTC checks every due is UTC and strictly increasing, so no slot is yielded twice.
func assertOrderedUTC(t *testing.T, got []call) {
	t.Helper()
	for i, c := range got {
		if c.due.Location() != time.UTC {
			t.Errorf("due %v is not UTC", c.due)
		}
		if i > 0 && !got[i-1].due.Before(c.due) {
			t.Errorf("due %v does not follow %v", c.due, got[i-1].due)
		}
	}
}

func assertDues(t *testing.T, got []call, want []time.Time) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d slots %v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if !got[i].due.Equal(want[i]) {
			t.Errorf("slot %d: got %v, want %v", i, got[i].due, want[i])
		}
	}
}

func assertTally(t *testing.T, got []call, want map[SlotState]int) {
	t.Helper()
	have := map[SlotState]int{}
	for _, c := range got {
		have[c.state]++
	}
	if !maps.Equal(have, want) {
		t.Errorf("tally %v, want %v", have, want)
	}
}

func TestReconcileValidation(t *testing.T) {
	base := Segment{Slot: Slot{Interval: 60}, From: t0, To: t0.Add(time.Hour)}
	with := func(f func(*Segment)) Segment {
		s := base
		f(&s)
		return s
	}
	now := t0.Add(2 * time.Hour)
	tests := []struct {
		name     string
		seg      Segment
		now      time.Time
		grace    time.Duration
		ev       map[int64]Evidence
		nilYield bool
		want     string
	}{
		{"interval below minimum", with(func(s *Segment) { s.Slot = Slot{Interval: MinInterval - 1} }), now, time.Minute, nil, false, "interval"},
		{"interval above maximum", with(func(s *Segment) { s.Slot = Slot{Interval: MaxInterval + 1} }), now, time.Minute, nil, false, "interval"},
		{"offset not below interval", with(func(s *Segment) { s.Slot = Slot{Interval: 60, Offset: 60} }), now, time.Minute, nil, false, "offset"},
		{"negative offset", with(func(s *Segment) { s.Slot = Slot{Interval: 60, Offset: -1} }), now, time.Minute, nil, false, "offset"},
		{"quiet half set", with(func(s *Segment) { s.Quiet = Quiet{Start: "22:00"} }), now, time.Minute, nil, false, "both be empty"},
		{"quiet unknown zone", with(func(s *Segment) { s.Quiet = Quiet{Start: "22:00", End: "06:00", Timezone: "Mars/Olympus"} }), now, time.Minute, nil, false, "IANA"},
		{"empty window", with(func(s *Segment) { s.To = s.From }), now, time.Minute, nil, false, "start must be before"},
		{"inverted window", with(func(s *Segment) { s.To = s.From.Add(-time.Hour) }), now, time.Minute, nil, false, "start must be before"},
		{"now before end", base, base.To.Add(-time.Nanosecond), time.Minute, nil, false, "now must not"},
		{"zero grace", base, now, 0, nil, false, "grace"},
		{"negative grace", base, now, -time.Nanosecond, nil, false, "grace"},
		{"nil yield", base, now, time.Minute, nil, true, "yield"},
		{"unknown result", base, now, time.Minute, map[int64]Evidence{epochMinute(t0): {Result: ResultFailure + 1}}, false, "unknown result"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			yield := func(time.Time, SlotState) error { calls++; return nil }
			if tc.nilYield {
				yield = nil
			}
			err := Reconcile(tc.seg, tc.now, tc.grace, tc.ev, yield)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
			if calls != 0 {
				t.Errorf("yield called %d times on invalid input", calls)
			}
		})
	}
}

// TODO(developer): windows starting before the Unix epoch are currently clamped to minute 0
// instead of being rejected; they should eventually fail validation.
func TestReconcileWindowBounds(t *testing.T) {
	hourly := Slot{Interval: 60}
	epoch := time.Unix(0, 0).UTC()
	plus5 := time.FixedZone("UTC+5", 5*3600)
	tests := []struct {
		name     string
		slot     Slot
		from, to time.Time
		want     []time.Time
	}{
		{"minute start is inclusive", hourly, t0, mins(60), []time.Time{t0}},
		{"start one nanosecond early", hourly, t0.Add(-time.Nanosecond), mins(60), []time.Time{t0}},
		{"partial second start skips slot", hourly, t0.Add(500 * time.Millisecond), mins(120), []time.Time{mins(60)}},
		{"end is exclusive", hourly, t0, mins(120), series(t0, time.Hour, 2)},
		{"end one nanosecond after slot", hourly, t0, mins(120).Add(time.Nanosecond), series(t0, time.Hour, 3)},
		{"gap without any slot", hourly, mins(1), mins(59), nil},
		{"offset slots", Slot{Interval: 60, Offset: 30}, t0, mins(120), series(mins(30), time.Hour, 2)},
		{"near epoch", Slot{Interval: 5}, epoch, epoch.Add(15 * time.Minute), series(epoch, 5*time.Minute, 3)},
		{"near epoch with offset", Slot{Interval: 5, Offset: 3}, epoch, epoch.Add(10 * time.Minute), series(epoch.Add(3*time.Minute), 5*time.Minute, 2)},
		{"non-UTC bounds yield UTC dues", hourly, t0.In(plus5), mins(60).In(plus5), []time.Time{t0}},
		{"no 14 day truncation", Slot{Interval: 1440}, t0, t0.Add(20 * 24 * time.Hour), series(t0, 24*time.Hour, 20)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seg := Segment{Slot: tc.slot, From: tc.from, To: tc.to}
			assertDues(t, mustRun(t, seg, tc.to.Add(time.Hour), time.Minute, nil), tc.want)
		})
	}
}

// Zero Evidence rows are passed as a nil map, so they also prove a missing key is the zero Evidence.
func TestReconcilePrecedence(t *testing.T) {
	const grace = 10 * time.Minute
	tests := []struct {
		name  string
		ev    Evidence
		quiet bool
		age   time.Duration
		want  SlotState
	}{
		{"success beats everything", Evidence{Result: ResultSuccess, Excluded: true, Unconfirmed: true}, true, time.Minute, ReceivedSuccess},
		{"received failure beats exclusion and grace", Evidence{Result: ResultFailure, Excluded: true, Unconfirmed: true}, true, time.Minute, ReceivedFailure},
		{"received failure after grace", Evidence{Result: ResultFailure}, false, time.Hour, ReceivedFailure},
		{"observed exclusion beats unconfirmed", Evidence{Excluded: true, Unconfirmed: true}, false, time.Hour, ExplainedExclusion},
		{"quiet hours beat unconfirmed", Evidence{Unconfirmed: true}, true, time.Hour, ExplainedExclusion},
		{"quiet hours beat pending", Evidence{}, true, time.Minute, ExplainedExclusion},
		{"unconfirmed beats pending", Evidence{Unconfirmed: true}, false, time.Minute, InsufficientHistory},
		{"unconfirmed beats missing", Evidence{Unconfirmed: true}, false, time.Hour, InsufficientHistory},
		{"empty slot inside grace", Evidence{}, false, time.Minute, PendingGrace},
		{"one nanosecond before grace deadline", Evidence{}, false, grace - time.Nanosecond, PendingGrace},
		{"exact grace boundary is missing", Evidence{}, false, grace, Missing},
		{"empty slot after grace", Evidence{}, false, time.Hour, Missing},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seg := Segment{Slot: Slot{Interval: 60}, From: t0, To: mins(1)}
			if tc.quiet {
				seg.Quiet = Quiet{Start: "00:00", End: "01:00"}
			}
			var ev map[int64]Evidence
			if tc.ev != (Evidence{}) {
				ev = map[int64]Evidence{epochMinute(t0): tc.ev}
			}
			got := mustRun(t, seg, t0.Add(tc.age), grace, ev)
			if len(got) != 1 || got[0].state != tc.want {
				t.Fatalf("got %v, want one %s", got, tc.want)
			}
		})
	}
}

func TestReconcileOvernightQuiet(t *testing.T) {
	utcNight := []int{0, 1, 2, 3, 4, 5, 22, 23}
	tests := []struct {
		name string
		zone string
		want []int
	}{
		{"empty zone is UTC", "", utcNight},
		{"explicit UTC", "UTC", utcNight},
		{"Tokyo night in UTC hours", "Asia/Tokyo", []int{13, 14, 15, 16, 17, 18, 19, 20}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seg := Segment{Slot: Slot{Interval: 60}, Quiet: Quiet{Start: "22:00", End: "06:00", Timezone: tc.zone}, From: t0, To: t0.Add(24 * time.Hour)}
			var hours []int
			for _, c := range mustRun(t, seg, seg.To.Add(time.Hour), time.Minute, nil) {
				if c.state == ExplainedExclusion {
					hours = append(hours, c.due.Hour())
				}
			}
			if !slices.Equal(hours, tc.want) {
				t.Errorf("quiet UTC hours %v, want %v", hours, tc.want)
			}
		})
	}
}

func TestReconcileRevisionChange(t *testing.T) {
	tests := []struct {
		name string
		segs []Segment
		want []time.Time
	}{
		{"boundary slot belongs to the new revision", []Segment{
			{Slot: Slot{Interval: 30}, From: t0, To: mins(120)},
			{Slot: Slot{Interval: 60}, From: mins(120), To: mins(240)},
		}, []time.Time{mins(0), mins(30), mins(60), mins(90), mins(120), mins(180)}},
		{"change clipped mid-interval", []Segment{
			{Slot: Slot{Interval: 60}, From: t0, To: mins(90)},
			{Slot: Slot{Interval: 60, Offset: 45}, From: mins(90), To: mins(240)},
		}, []time.Time{mins(0), mins(60), mins(105), mins(165), mins(225)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []call
			for _, seg := range tc.segs {
				got = append(got, mustRun(t, seg, seg.To, time.Minute, nil)...)
			}
			assertOrderedUTC(t, got)
			assertDues(t, got, tc.want)
		})
	}
}

// Thirty days of hourly UTC slots is exactly 720 regardless of local offset changes.
func TestReconcileDenominator(t *testing.T) {
	const day = 24 * time.Hour
	start := time.Date(2026, time.March, 15, 0, 0, 0, 0, time.UTC) // Europe moves to summer time on 29 March 2026
	switchAt := start.Add(15 * day)
	end := start.Add(30 * day)
	tests := []struct {
		name string
		segs []Segment
		ev   map[int64]Evidence
		want map[SlotState]int
	}{
		{
			// One local 01:00 per Amsterdam date from 15 March to 14 April: 31 exclusions.
			name: "quiet zone changes offset",
			segs: []Segment{{Slot: Slot{Interval: 60}, Quiet: Quiet{Start: "01:00", End: "02:00", Timezone: "Europe/Amsterdam"}, From: start, To: end}},
			want: map[SlotState]int{ExplainedExclusion: 31, Missing: 689},
		},
		{
			name: "schedule offset changes mid-window",
			segs: []Segment{
				{Slot: Slot{Interval: 60}, From: start, To: switchAt},
				{Slot: Slot{Interval: 60, Offset: 30}, From: switchAt, To: end},
			},
			ev: map[int64]Evidence{
				epochMinute(start):                              {Result: ResultFailure},
				epochMinute(switchAt):                           {Result: ResultSuccess}, // old offset after the change: not a slot
				epochMinute(switchAt.Add(30 * time.Minute)):     {Result: ResultFailure},
				epochMinute(start.Add(20*day + 30*time.Minute)): {Result: ResultSuccess},
			},
			want: map[SlotState]int{ReceivedFailure: 2, ReceivedSuccess: 1, Missing: 717},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []call
			for _, seg := range tc.segs {
				got = append(got, mustRun(t, seg, seg.To.Add(day), time.Hour, tc.ev)...)
			}
			assertOrderedUTC(t, got)
			if len(got) != 720 {
				t.Fatalf("got %d slots, want exactly 720", len(got))
			}
			assertTally(t, got, tc.want)
		})
	}
}

// Reconcile has no notion of manual runs: any Result keyed on a slot minute is trusted, so the caller
// must drop manual and duplicate results before building evidence. Off-slot keys are never read.
func TestReconcileIgnoresOffSlotEvidence(t *testing.T) {
	seg := Segment{Slot: Slot{Interval: 60}, From: t0, To: mins(120)}
	ev := map[int64]Evidence{
		epochMinute(mins(7)):  {Result: ResultSuccess}, // manual retry after a missed slot
		epochMinute(mins(60)): {Result: ResultSuccess},
	}
	got := mustRun(t, seg, mins(180), 30*time.Minute, ev)
	assertDues(t, got, []time.Time{t0, mins(60)})
	if got[0].state != Missing || got[1].state != ReceivedSuccess {
		t.Errorf("states %s, %s; want %s, %s", got[0].state, got[1].state, Missing, ReceivedSuccess)
	}
}

func TestReconcileErrorPropagation(t *testing.T) {
	stop := errors.New("stop")
	seg := Segment{Slot: Slot{Interval: 60}, From: t0, To: mins(180)}
	tests := []struct {
		name      string
		ev        map[int64]Evidence
		failOn    int
		wantErr   error
		wantMsg   string
		wantCalls int
	}{
		{"yield error is returned and stops iteration", nil, 2, stop, "stop", 2},
		{"unknown result after earlier slots", map[int64]Evidence{epochMinute(mins(60)): {Result: 9}}, 0, nil, "unknown result", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := Reconcile(seg, seg.To, time.Minute, tc.ev, func(time.Time, SlotState) error {
				calls++
				if calls == tc.failOn {
					return stop
				}
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("err = %v, want one containing %q", err, tc.wantMsg)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if calls != tc.wantCalls {
				t.Errorf("yield called %d times, want %d", calls, tc.wantCalls)
			}
		})
	}
}
