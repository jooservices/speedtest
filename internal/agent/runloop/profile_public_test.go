//go:build speedtest_public

package runloop

import (
	"errors"
	"testing"

	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
)

func TestPublicPinnedFailureDoesNotRetryWithAutomaticSelection(t *testing.T) {
	measurement := &pinnedFailureEngine{}
	runner, err := netpath.NewRunner(measurement, "http://127.0.0.1:1", "fixture-token", netpath.Binding{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = runWithServerFallbackForEngine(t.Context(), runner, 54321, engine.DefaultTimeout, true)
	var failure *engine.RunError
	if !errors.As(err, &failure) || failure.Class != engine.ServerUnavailable {
		t.Fatalf("expected unavailable target, got %v", err)
	}
	if len(measurement.calls) != 1 || measurement.calls[0].ServerID != 54321 {
		t.Fatalf("expected exactly one pinned invocation, got %+v", measurement.calls)
	}
}
