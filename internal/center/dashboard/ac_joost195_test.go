package dashboard

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/alerts"
	"github.com/jooservices/speedtest/internal/center/stats"
)

func TestAC1MissingNodeIdentifierFailsTheSnapshot(t *testing.T) {
	t.Run("absent identifier", func(t *testing.T) {
		assertAbsentNodeIdentifierFails(t)
	})
	t.Run("typed identifier", func(t *testing.T) {
		assertTypedNodeIdentifierJoins(t)
	})
}

func assertAbsentNodeIdentifierFails(t *testing.T) {
	t.Helper()
	store, _, _ := newStore(&fakeStats{})
	store.Nodes = &fakeNodes{views: []NodeView{{Node: map[string]any{"name": "no-id"}}}}
	snap, err := store.Snapshot(t.Context(), window())
	if err == nil || len(snap.Nodes) != 0 || !errors.Is(err, ErrMissingNodeID) {
		t.Fatalf("missing node identifier returned err=%v cards=%d", err, len(snap.Nodes))
	}
}

func assertTypedNodeIdentifierJoins(t *testing.T) {
	t.Helper()
	f := &fakeStats{
		summaries: []stats.SummaryComparison{{NodeID: "n000", Current: summary(fp(90), fp(80), 9, 10)}},
		series:    []stats.Series{{NodeID: strPtr("n000"), Points: []stats.Point{{TS: time.Unix(0, 0).UTC(), Value: fp(1), Count: 1}}}},
	}
	store, _, _ := newStore(f)
	store.Nodes = &fakeNodes{views: []NodeView{{ID: "n000", Node: map[string]any{"name": "no-map-key"}}}}
	snap, err := store.Snapshot(t.Context(), window())
	if err != nil || len(snap.Nodes) != 1 || snap.Nodes[0].Node["id"] != nil || snap.Nodes[0].Summary.Count != 10 || len(snap.Nodes[0].Sparkline) != 1 {
		t.Fatalf("typed join = err %v cards %+v", err, snap.Nodes)
	}
}

func TestAC2NotifyIPAPIAndDashboardDoNotImportNeighborLayers(t *testing.T) {
	checks := []struct{ pkg, forbidden string }{
		{"github.com/jooservices/speedtest/internal/center/notify", "github.com/jooservices/speedtest/internal/center/report"},
		{"github.com/jooservices/speedtest/internal/center/ipapi", "github.com/jooservices/speedtest/internal/center/ownerapi"},
		{"github.com/jooservices/speedtest/internal/center/dashboard", "github.com/jooservices/speedtest/internal/center/ownerapi"},
	}
	for _, check := range checks {
		assertDirectImportAbsent(t, check.pkg, check.forbidden)
	}
}

func assertDirectImportAbsent(t *testing.T, pkg, forbidden string) {
	t.Helper()
	cmd := exec.Command("go", "list", "-f", "{{join .Imports \"\\n\"}}", pkg)
	cmd.Dir = filepath.Clean(filepath.Join("..", "..", ".."))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list %s: %v\n%s", pkg, err, out)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == forbidden {
			t.Errorf("%s imports %s", pkg, forbidden)
		}
	}
}

func TestAC3DashboardSnapshotJSONMatchesRecordedFixture(t *testing.T) {
	got, err := json.Marshal(recordedDashboardSnapshot(t))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONFixture(t, "ac3_snapshot.json", got)
}

func recordedDashboardSnapshot(t *testing.T) Snapshot {
	t.Helper()
	f := &fakeStats{
		current:  stats.FleetMetrics{Ping: fp(12.5), IPChanges: 3},
		previous: stats.FleetMetrics{Ping: fp(12.5), IPChanges: 3},
		summaries: []stats.SummaryComparison{
			{NodeID: "n000", Current: summary(fp(90), fp(80), 9, 10), Previous: summary(fp(50), nil, 1, 4)},
			{NodeID: "n001", Current: summary(fp(70), nil, 3, 10), Previous: summary(nil, nil, 0, 0)},
		},
		series: []stats.Series{{NodeID: strPtr("n000"), Points: []stats.Point{{TS: time.Unix(0, 0).UTC(), Value: fp(1), Count: 1}}}},
	}
	store, _, al := newStore(f)
	al.events, al.total = []alerts.Event{{ID: "e1"}}, 17
	snap, err := store.Snapshot(t.Context(), window())
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func assertJSONFixture(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("recorded fixture %s: %v", name, err)
	}
	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
		t.Fatalf("fixture %s mismatch\n got %s\nwant %s", name, got, want)
	}
}
