package geo

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// wakeSource reports saved settings with updates disabled, so no check reaches
// the network, and counts how often the updater reads them again.
type wakeSource struct {
	reads   atomic.Int32
	changed chan struct{}
}

func (s *wakeSource) ReadGeoUpdaterSettings(context.Context) (string, bool, bool, error) {
	s.reads.Add(1)
	return "", false, true, nil
}

func (s *wakeSource) GeoUpdaterChanged() <-chan struct{} { return s.changed }

type plainSource struct{}

func (plainSource) ReadGeoUpdaterSettings(context.Context) (string, bool, bool, error) {
	return "", false, true, nil
}

func waitForReads(t *testing.T, source *wakeSource, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for source.reads.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("settings read %d times, want %d", source.reads.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRunRereadsSettingsOnlyAfterChangeSignal(t *testing.T) {
	r, _ := reader(t, true)
	source := &wakeSource{changed: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.run(ctx, StoredSettings{Source: source}, time.Hour)
	}()
	waitForReads(t, source, 1)
	time.Sleep(20 * time.Millisecond)
	if got := source.reads.Load(); got != 1 {
		t.Fatalf("settings read again %d times without a change", got-1)
	}
	source.changed <- struct{}{}
	waitForReads(t, source, 2)
	time.Sleep(20 * time.Millisecond)
	if got := source.reads.Load(); got != 2 {
		t.Fatalf("one change caused %d re-reads", got-1)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("updater ignored cancellation")
	}
}

func TestSettingsWithoutChangeSignalNeverWake(t *testing.T) {
	for name, settings := range map[string]UpdaterSettings{
		"environment":      EnvironmentSettings{},
		"no source":        StoredSettings{Fallback: EnvironmentSettings{}},
		"source no signal": StoredSettings{Source: plainSource{}},
	} {
		if settingsChanges(settings) != nil {
			t.Fatalf("%s settings returned a change signal", name)
		}
	}
}
