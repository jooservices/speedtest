package report

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/jooservices/speedtest/internal/shared/slotevidence"
)

const skipTestRevision = "4096.8191"

func testSkip(t *testing.T, i int) slotevidence.Skip {
	t.Helper()
	from := int64(28000000 + i*10)
	sk := slotevidence.Skip{Engine: "ookla", Revision: skipTestRevision, From: from, Through: from + 4}
	if !sk.Valid() {
		t.Fatal("test skip invalid")
	}
	return sk
}

func saveSkip(t *testing.T, s *Spool, sk slotevidence.Skip) {
	t.Helper()
	if err := s.SaveSkip(sk); err != nil {
		t.Fatal(err)
	}
}

func pendingSkips(t *testing.T, s *Spool) ([]slotevidence.Skip, int64) {
	t.Helper()
	sks, last, err := s.PendingSkips()
	if err != nil {
		t.Fatal(err)
	}
	return sks, last
}

func ackSkips(t *testing.T, s *Spool, seq int64) {
	t.Helper()
	if err := s.AckSkips(seq); err != nil {
		t.Fatal(err)
	}
}

func closeSkipSpool(t *testing.T, s *Spool) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireSkipOrder(t *testing.T, got, want []slotevidence.Skip) {
	t.Helper()
	for i := range want {
		if got[i] != want[i] {
			t.Fatal("skip order or dedup wrong", got)
		}
	}
}

func TestSkipsRestartAndRepeat(t *testing.T) {
	dir := privateDir(t)
	s := openSpool(t, SpoolConfig{Dir: dir})
	a, b := testSkip(t, 0), testSkip(t, 1)
	c1, c2, c3 := a, a, a
	c1.Through++
	c2.From--
	c3.Revision = "4096.8192"
	for _, sk := range []slotevidence.Skip{a, b, a, b, c1, c2, c3, c1} {
		saveSkip(t, s, sk)
	}
	closeSkipSpool(t, s)
	s = openSpool(t, SpoolConfig{Dir: dir})
	got, last := pendingSkips(t, s)
	want := []slotevidence.Skip{a, b, c1, c2, c3}
	if len(got) != len(want) || last <= 0 {
		t.Fatal("restart lost skips", got, last)
	}
	requireSkipOrder(t, got, want)
	ackSkips(t, s, last)
	if got, _ := pendingSkips(t, s); len(got) != 0 {
		t.Fatal("ack did not drain", got)
	}
	closeSkipSpool(t, s)
	s = openSpool(t, SpoolConfig{Dir: dir})
	saveSkip(t, s, a)
	got, next := pendingSkips(t, s)
	if len(got) != 1 || got[0] != a || next <= last {
		t.Fatal("sequence reused after deletion", got, next, last)
	}
}

func TestSkipsInvalid(t *testing.T) {
	s := openSpool(t, SpoolConfig{})
	ok := testSkip(t, 0)
	bad := []slotevidence.Skip{
		{},
		{Engine: ok.Engine, Revision: "01.2", From: ok.From, Through: ok.Through},
		{Engine: ok.Engine, Revision: ok.Revision, From: ok.Through, Through: ok.From},
		{Engine: ok.Engine, Revision: ok.Revision, From: 0, Through: ok.Through},
		{Engine: "not-a-fleet-engine", Revision: ok.Revision, From: ok.From, Through: ok.Through},
	}
	for _, sk := range bad {
		if err := s.SaveSkip(sk); err == nil {
			t.Fatal("invalid skip accepted", sk)
		}
	}
	if got, last := pendingSkips(t, s); len(got) != 0 || last != 0 {
		t.Fatal("invalid skip stored", got, last)
	}
	if err := s.AckSkips(-1); err == nil {
		t.Fatal("negative ack accepted")
	}
	if err := s.AckSkips(1); err == nil {
		t.Fatal("unassigned ack accepted")
	}
	ackSkips(t, s, 0)
}

func TestSkipsStaleAck(t *testing.T) {
	s := openSpool(t, SpoolConfig{})
	a, b, c := testSkip(t, 0), testSkip(t, 1), testSkip(t, 2)
	saveSkip(t, s, a)
	saveSkip(t, s, b)
	_, first := pendingSkips(t, s)
	saveSkip(t, s, c)
	ackSkips(t, s, first)
	ackSkips(t, s, first)
	got, last := pendingSkips(t, s)
	if len(got) != 1 || got[0] != c || last <= first {
		t.Fatal("replayed ack removed later skip", got, last)
	}
	ackSkips(t, s, first-1)
	ackSkips(t, s, first)
	if got, _ := pendingSkips(t, s); len(got) != 1 || got[0] != c {
		t.Fatal("stale ack removed later skip", got)
	}
}

func requireEvictionLog(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, "skip backlog cap reached") || strings.Contains(out, skipTestRevision) {
		t.Fatal("eviction warning missing or leaks identifiers", out)
	}
}

func requireBatchAscending(t *testing.T, got []slotevidence.Skip, offset int) {
	t.Helper()
	for i, sk := range got {
		if sk != testSkip(t, offset+i) {
			t.Fatal("batch not oldest ascending", i, sk)
		}
	}
}

func TestSkipsBatchAndPruning(t *testing.T) {
	var logs bytes.Buffer
	limit := slotevidence.MaxSkips + 8
	s, err := Open(SpoolConfig{Dir: privateDir(t), MaxResults: limit}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := result(t)
	appendResult(t, s, r)
	const extra = 3
	for i := 0; i < limit+extra; i++ {
		saveSkip(t, s, testSkip(t, i))
	}
	requireEvictionLog(t, logs.String())
	got, last := pendingSkips(t, s)
	if len(got) != slotevidence.MaxSkips || last != int64(extra+slotevidence.MaxSkips) {
		t.Fatal("batch not bounded", len(got), last)
	}
	requireBatchAscending(t, got, extra)
	ackSkips(t, s, last)
	got, last = pendingSkips(t, s)
	if len(got) != limit-slotevidence.MaxSkips || got[0] != testSkip(t, extra+slotevidence.MaxSkips) || last != int64(limit+extra) {
		t.Fatal("remaining batch wrong", len(got), last)
	}
	if rs := peek(t, s, 10); len(rs) != 1 || rs[0].ID != r.ID {
		t.Fatal("skip pruning changed result retention")
	}
}

func TestSkipsClosed(t *testing.T) {
	s := openSpool(t, SpoolConfig{})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSkip(testSkip(t, 0)); err == nil {
		t.Fatal("save on closed spool succeeded")
	}
	if _, _, err := s.PendingSkips(); err == nil {
		t.Fatal("pending on closed spool succeeded")
	}
	if err := s.AckSkips(0); err == nil {
		t.Fatal("ack on closed spool succeeded")
	}
}

func TestSkipsConcurrentAppends(t *testing.T) {
	s := openSpool(t, SpoolConfig{})
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(sk slotevidence.Skip) {
			defer wg.Done()
			errs <- s.SaveSkip(sk)
			errs <- s.SaveSkip(sk)
		}(testSkip(t, i))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, last := pendingSkips(t, s)
	if len(got) != n || last <= 0 {
		t.Fatal("concurrent skips lost or duplicated", len(got), last)
	}
	seen := make(map[slotevidence.Skip]bool)
	for _, sk := range got {
		seen[sk] = true
	}
	for i := 0; i < n; i++ {
		if !seen[testSkip(t, i)] {
			t.Fatal("missing concurrent skip", i)
		}
	}
}
