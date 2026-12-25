package runloop

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/agent/control"
	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/report"
	"github.com/jooservices/speedtest/internal/agent/sched"
	"github.com/jooservices/speedtest/internal/shared/failureclass"
	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

var slotTestBase = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

func newSlotTestLoop(t *testing.T, revision string) *Loop {
	t.Helper()
	spool, err := report.Open(report.SpoolConfig{Dir: filepath.Join(t.TempDir(), "spool")}, quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = spool.Close() })
	cfg := measurementConfig{name: "ookla"}
	return &Loop{
		spool:         spool,
		logger:        quietLogger(),
		cfg:           cfg,
		engineConfigs: map[string]measurementConfig{"ookla": cfg},
		revision:      revision,
		commands:      map[string]commandState{},
		notify:        make(chan struct{}, 1),
		fatal:         make(chan error, 1),
	}
}

func slotTestSchedule(revision string) sched.Schedule {
	return sched.Schedule{Engine: "ookla", Revision: revision}
}

func slotTestPending(t *testing.T, l *Loop) []slotevidence.Skip {
	t.Helper()
	skips, _, err := l.spool.PendingSkips()
	if err != nil {
		t.Fatal(err)
	}
	return skips
}

func slotTestResults(t *testing.T, l *Loop) []report.Result {
	t.Helper()
	res, err := l.spool.Peek(10)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func slotTestResult(t *testing.T) report.Result {
	t.Helper()
	res, err := report.FromEngine(engine.Result{Error: "speedtest: network path unavailable"}, report.Options{IP: "198.51.100.7", Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	res.TS = time.Now().UTC().Format(time.RFC3339)
	return res
}

func TestRunSlotDiscardsStaleOrInvalidRevisionWithoutMeasuring(t *testing.T) {
	cases := map[string]struct {
		loop, slot, engine string
		at                 time.Time
	}{
		"opted out":        {"", "2.1", "ookla", slotTestBase},
		"no revision":      {"2.1", "", "ookla", slotTestBase},
		"invalid revision": {"2.1", "02.1", "ookla", slotTestBase},
		"stale revision":   {"2.1", "1.9", "ookla", slotTestBase},
		"no engine":        {"2.1", "2.1", "", slotTestBase},
		"invalid minute":   {"2.1", "2.1", "ookla", time.Time{}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l := newSlotTestLoop(t, tc.loop)
			if err := l.RunSlot(t.Context(), sched.Schedule{Engine: tc.engine, Revision: tc.slot}, tc.at); err != nil {
				t.Fatalf("RunSlot err = %v", err)
			}
			if got := slotTestResults(t, l); len(got) != 0 {
				t.Fatalf("stale slot measured: %+v", got)
			}
			if got := slotTestPending(t, l); len(got) != 0 {
				t.Fatalf("stale slot recorded skips: %+v", got)
			}
		})
	}
}

func checkSlotSkipEvidence(t *testing.T, l *Loop, want slotevidence.Skip, format string, ackAfter bool) {
	t.Helper()
	hb, ack := l.slotEvidence()
	if hb == nil || len(hb.Skips) != 1 || hb.Skips[0] != want || ack == nil {
		t.Fatalf(format, hb)
	}
	if ackAfter {
		ack()
	}
}

func TestSkipSlotsRangeAckRetainsLaterSkip(t *testing.T) {
	l := newSlotTestLoop(t, "2.1")
	sch := slotTestSchedule("2.1")
	first := unixMinute(slotTestBase)
	l.SkipSlots(sch, slotTestBase, slotTestBase.Add(2*time.Minute))
	want := slotevidence.Skip{Engine: "ookla", Revision: "2.1", From: first, Through: first + 2}
	hb, ack := l.slotEvidence()
	if hb == nil || hb.Revision != "2.1" || len(hb.Skips) != 1 || hb.Skips[0] != want || ack == nil {
		t.Fatalf("evidence = %+v ack=%v", hb, ack != nil)
	}
	l.SkipSlots(sch, slotTestBase.Add(10*time.Minute), slotTestBase.Add(10*time.Minute))
	ack()
	later := slotevidence.Skip{Engine: "ookla", Revision: "2.1", From: first + 10, Through: first + 10}
	if got := slotTestPending(t, l); len(got) != 1 || got[0] != later {
		t.Fatalf("pending after stale ack = %+v, want [%+v]", got, later)
	}
	checkSlotSkipEvidence(t, l, later, "second evidence = %+v", true)
	if got := slotTestPending(t, l); len(got) != 0 {
		t.Fatalf("pending after ack = %+v", got)
	}
}

func TestSlotEvidenceSpoolErrorSendsRevisionWithoutAck(t *testing.T) {
	l := newSlotTestLoop(t, "2.1")
	if err := l.spool.Close(); err != nil {
		t.Fatal(err)
	}
	l.SkipSlots(slotTestSchedule("2.1"), slotTestBase, slotTestBase)
	hb, ack := l.slotEvidence()
	if hb == nil || hb.Revision != "2.1" || hb.Skips != nil || ack != nil {
		t.Fatalf("evidence = %+v ack=%v", hb, ack != nil)
	}
}

func TestSlotEvidenceOptOutRecordsNoMetadata(t *testing.T) {
	l := newSlotTestLoop(t, "")
	l.SkipSlots(slotTestSchedule("2.1"), slotTestBase, slotTestBase.Add(time.Minute))
	if got := slotTestPending(t, l); len(got) != 0 {
		t.Fatalf("opted-out skips = %+v", got)
	}
	if hb, ack := l.slotEvidence(); hb != nil || ack != nil {
		t.Fatalf("opted-out evidence = %+v", hb)
	}
	if recorded, err := l.spoolSlotResult("ookla", "", slotTestResult(t), nil); err != nil || !recorded {
		t.Fatalf("recorded = %v, error = %v; want true, nil", recorded, err)
	}
	if got := slotTestResults(t, l); len(got) != 1 || got[0].Slot != nil {
		t.Fatalf("opted-out results = %+v", got)
	}
}

func TestScheduledResultPersistsSlotMetadata(t *testing.T) {
	l := newSlotTestLoop(t, "2.1")
	ev := &slotevidence.Slot{Revision: "2.1", Minute: unixMinute(slotTestBase)}
	if recorded, err := l.spoolSlotResult("ookla", "", slotTestResult(t), ev); err != nil || !recorded {
		t.Fatalf("recorded = %v, error = %v; want true, nil", recorded, err)
	}
	got := slotTestResults(t, l)
	if len(got) != 1 || got[0].Slot == nil || *got[0].Slot != *ev {
		t.Fatalf("results = %+v", got)
	}
	if p := slotTestPending(t, l); len(p) != 0 {
		t.Fatalf("recorded result also skipped: %+v", p)
	}
}

func TestProviderBlockedSlotRecordsSkip(t *testing.T) {
	l := newSlotTestLoop(t, "2.1")
	l.rateLimits = report.NewRateLimitGate(report.DefaultRateLimitBackoff(), func() time.Time { return slotTestBase })
	l.rateLimits.ObserveFailure("ookla", "rate_limited")
	if !l.rateLimits.Blocked("ookla") {
		t.Fatal("precondition: provider backoff not active")
	}
	minute := unixMinute(slotTestBase)
	_, name, start, err := l.admitSlot("ookla", slotevidence.Slot{Revision: "2.1", Minute: minute})
	if start || err != nil || name != "ookla" {
		t.Fatalf("admit start=%v name=%q err=%v", start, name, err)
	}
	want := slotevidence.Skip{Engine: "ookla", Revision: "2.1", From: minute, Through: minute}
	if got := slotTestPending(t, l); len(got) != 1 || got[0] != want {
		t.Fatalf("pending = %+v, want [%+v]", got, want)
	}
	if got := slotTestResults(t, l); len(got) != 0 {
		t.Fatalf("blocked slot measured: %+v", got)
	}
}

func TestSlotRevisionRequiresOptInNamedEnginesAndValidRevision(t *testing.T) {
	named := []control.ScheduleInput{{Engine: "ookla", Interval: 30, Enabled: true}}
	cases := map[string]struct {
		remote control.AgentConfig
		inputs []control.ScheduleInput
		want   string
	}{
		"enabled":            {control.AgentConfig{SlotEvidence: true, Revision: "2.1"}, named, "2.1"},
		"disabled":           {control.AgentConfig{Revision: "2.1"}, named, ""},
		"legacy no engines":  {control.AgentConfig{SlotEvidence: true, Revision: "2.1"}, nil, ""},
		"malformed revision": {control.AgentConfig{SlotEvidence: true, Revision: "02.1"}, named, ""},
		"missing revision":   {control.AgentConfig{SlotEvidence: true}, named, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := slotRevision(tc.remote, tc.inputs); got != tc.want {
				t.Fatalf("slotRevision = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRejectedConfigKeepsAppliedRevision(t *testing.T) {
	cases := map[string]struct {
		loop   string
		remote control.AgentConfig
	}{
		"invalid threads":     {"2.1", control.AgentConfig{SlotEvidence: true, Revision: "3.0", Threads: 65}},
		"invalid server":      {"2.1", control.AgentConfig{SlotEvidence: true, Revision: "3.0", Server: []byte("null")}},
		"opted out stays off": {"", control.AgentConfig{SlotEvidence: true, Revision: "3.0", Threads: 65}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			l := newSlotTestLoop(t, tc.loop)
			if err := l.applyConfig(tc.remote, sched.Schedule{}); err == nil {
				t.Fatal("invalid config accepted")
			}
			if l.revision != tc.loop {
				t.Fatalf("revision = %q, want %q", l.revision, tc.loop)
			}
			if _, ok := l.engineConfigs["ookla"]; !ok || len(l.engineConfigs) != 1 {
				t.Fatalf("engine configs replaced: %+v", l.engineConfigs)
			}
			hb, _ := l.slotEvidence()
			if tc.loop == "" {
				if hb != nil {
					t.Fatalf("opted-out evidence = %+v", hb)
				}
				return
			}
			if hb == nil || hb.Revision != tc.loop {
				t.Fatalf("acknowledged revision = %+v, want %q", hb, tc.loop)
			}
		})
	}
}

func TestSuppressedRateLimitedSlotResultRecordsSkip(t *testing.T) {
	l := newSlotTestLoop(t, "2.1")
	l.rateLimits = report.NewRateLimitGate(report.DefaultRateLimitBackoff(), func() time.Time { return slotTestBase })
	res := slotTestResult(t)
	res.Status, res.FailureClass = report.StatusFailed, failureclass.RateLimited
	minute := unixMinute(slotTestBase)
	first := &slotevidence.Slot{Revision: "2.1", Minute: minute}
	if recorded, err := l.spoolSlotResult("ookla", "", res, first); err != nil || !recorded {
		t.Fatalf("recorded = %v, error = %v; want true, nil", recorded, err)
	}
	if !l.rateLimits.Blocked("ookla") {
		t.Fatal("precondition: provider backoff not active")
	}
	if recorded, err := l.spoolSlotResult("ookla", "", res, &slotevidence.Slot{Revision: "2.1", Minute: minute + 1}); err != nil || recorded {
		t.Fatalf("recorded = %v, error = %v; want false, nil", recorded, err)
	}
	if got := slotTestResults(t, l); len(got) != 1 || got[0].Slot == nil || *got[0].Slot != *first {
		t.Fatalf("results = %+v, want only first rate-limited slot", got)
	}
	want := slotevidence.Skip{Engine: "ookla", Revision: "2.1", From: minute + 1, Through: minute + 1}
	if got := slotTestPending(t, l); len(got) != 1 || got[0] != want {
		t.Fatalf("pending = %+v, want [%+v]", got, want)
	}
}

func TestSlotSkipAckFailureKeepsSkipsPending(t *testing.T) {
	l := newSlotTestLoop(t, "2.1")
	dir := filepath.Join(t.TempDir(), "spool")
	open := func() *report.Spool {
		t.Helper()
		s, err := report.Open(report.SpoolConfig{Dir: dir}, quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := open()
	l.spool = first
	l.SkipSlots(slotTestSchedule("2.1"), slotTestBase, slotTestBase)
	want := slotevidence.Skip{Engine: "ookla", Revision: "2.1", From: unixMinute(slotTestBase), Through: unixMinute(slotTestBase)}
	hb, ack := l.slotEvidence()
	if hb == nil || len(hb.Skips) != 1 || hb.Skips[0] != want || ack == nil {
		t.Fatalf("evidence = %+v ack=%v", hb, ack != nil)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	ack()
	reopened := open()
	t.Cleanup(func() { _ = reopened.Close() })
	l.spool = reopened
	if got := slotTestPending(t, l); len(got) != 1 || got[0] != want {
		t.Fatalf("pending after failed ack = %+v, want [%+v]", got, want)
	}
	checkSlotSkipEvidence(t, l, want, "resent evidence = %+v", false)
}
