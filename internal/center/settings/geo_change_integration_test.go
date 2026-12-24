//go:build integration

package settings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
)

// geoChangeStep is one save in sequence; reject names the error a rejected save
// must return, and want whether an updater wake-up must be pending afterwards.
type geoChangeStep struct {
	name   string
	reject error
	mutate func(*SettingsInput)
	want   bool
}

// TestGeoUpdaterChangedSignalsOnlyCommittedUpdaterChanges saves through the real
// database and checks the pending wake-up after every save. Replace signals
// synchronously after commit, so a non-blocking receive is deterministic.
func TestGeoUpdaterChangedSignalsOnlyCommittedUpdaterChanges(t *testing.T) {
	ctx := context.Background()
	defaults := Defaults("")
	// A known default keeps the first save from also changing the switch.
	defaults.GeoAutoUpdate = false
	store := NewPostgresStore(settingsPool(t), integrationCipher(t), defaults)
	changes := store.GeoUpdaterChanged()
	if changes == nil || store.GeoUpdaterChanged() != changes {
		t.Fatal("store must expose one stable change channel")
	}
	_, etag, err := store.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := validInputWithSecrets()
	input.GeoAutoUpdate = false

	steps := []geoChangeStep{
		{name: "first save makes stored settings authoritative", want: true},
		{name: "same values saved again"},
		{name: "unrelated preference changed", mutate: func(in *SettingsInput) { in.RetentionDays++ }},
		{name: "stale save enabling updates", reject: ErrStale, mutate: setGeoAutoUpdate(true)},
		{name: "unconditional save enabling updates", reject: ErrPreconditionRequired, mutate: setGeoAutoUpdate(true)},
		{name: "stale save supplying a licence key", reject: ErrStale, mutate: supplyGeoKey(t)},
		{name: "updates enabled", mutate: setGeoAutoUpdate(true), want: true},
		{name: "updates enabled again"},
		{name: "updates disabled", mutate: setGeoAutoUpdate(false), want: true},
		{name: "licence key supplied", mutate: supplyGeoKey(t), want: true},
		{name: "next save keeps the stored key"},
		{name: "another licence key supplied", mutate: supplyGeoKey(t), want: true},
	}
	for _, step := range steps {
		etag = runGeoChangeStep(t, store, etag, &input, step)
	}
}

// runGeoChangeStep saves one step without resupplying earlier keys and keeps
// the input and ETag only when the save commits.
func runGeoChangeStep(t *testing.T, store *PostgresStore, etag string, input *SettingsInput, step geoChangeStep) string {
	t.Helper()
	next := *input
	next.GeoKey = nil
	if step.mutate != nil {
		step.mutate(&next)
	}
	_, newETag, err := store.Replace(context.Background(), ifMatchFor(step.reject, etag), next)
	if !errors.Is(err, step.reject) {
		t.Fatalf("%s: Replace error = %v, want %v", step.name, err, step.reject)
	}
	if got := pendingSignal(store.GeoUpdaterChanged()); got != step.want {
		t.Fatalf("%s: updater change signalled = %t, want %t", step.name, got, step.want)
	}
	if err != nil {
		return etag
	}
	*input = next
	return newETag
}

// ifMatchFor returns the precondition a step sends: none, a revision that is
// never current after the first save, or the current ETag.
func ifMatchFor(reject error, etag string) string {
	switch {
	case errors.Is(reject, ErrPreconditionRequired):
		return ""
	case errors.Is(reject, ErrStale):
		return quoteETag(0)
	default:
		return etag
	}
}

func setGeoAutoUpdate(enabled bool) func(*SettingsInput) {
	return func(in *SettingsInput) { in.GeoAutoUpdate = enabled }
}

// supplyGeoKey sets a freshly generated synthetic licence key that is never logged.
func supplyGeoKey(t *testing.T) func(*SettingsInput) {
	return func(in *SettingsInput) {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal("cannot generate a synthetic licence key")
		}
		key := "synthetic-" + hex.EncodeToString(raw)
		in.GeoKey = &key
	}
}

// pendingSignal consumes and reports a pending wake-up without blocking.
func pendingSignal(changes <-chan struct{}) bool {
	select {
	case <-changes:
		return true
	default:
		return false
	}
}
