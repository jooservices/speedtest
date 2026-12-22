package alerts

import (
	"testing"
	"time"
)

// JOOST-225: an unacknowledged event stamped ahead of the center clock is listed by Activity (no ts bound), so the
// bulk preview must pin an asOf that still includes it; otherwise the dialog shows fewer alerts than the list.
func TestPreviewInstantCoversEventAheadOfCenterClock(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	ahead := now.Add(2 * time.Minute)
	pinned := previewInstant(now, &ahead)
	if !pinned.Equal(ahead) {
		t.Fatalf("pinned %v, want newest ts %v", pinned, ahead)
	}
	_, args := eventWhere(EventFilter{State: "all", Unacked: "true", AsOf: pinned})
	if bound, ok := args[6].(time.Time); !ok || bound.Before(ahead) {
		t.Fatalf("asOf bound %v excludes the event at %v", args[6], ahead)
	}
}

func TestPreviewInstantKeepsCenterClockOtherwise(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	older := now.Add(-30 * 24 * time.Hour)
	if got := previewInstant(now, &older); !got.Equal(now) {
		t.Fatalf("older event: pinned %v, want %v", got, now)
	}
	if got := previewInstant(now, nil); !got.Equal(now) {
		t.Fatalf("no matching event: pinned %v, want %v", got, now)
	}
	local := now.In(time.FixedZone("ahead", 7*3600))
	if got := previewInstant(local, nil); got.Location() != time.UTC {
		t.Fatalf("pinned instant not UTC: %v", got)
	}
}
