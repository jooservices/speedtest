//go:build integration && linux

package runloop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jooservices/speedtest/internal/agent/testutil"
	"github.com/jooservices/speedtest/internal/center/agentapi"
)

func TestAC1ScheduledOoklaVersionJoinsStoredOutcomeIntegration(t *testing.T) {
	pool, ctx := openRunloopIntegrationDB(t)
	addDiagnosticNode(t, ctx, pool)
	cfg := bootstrap(t)
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("SPEEDTEST_FAKE_VERSION_CALLS", calls)
	t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 1.2.0.84 (ea6b6773cf) Linux/x86_64-linux-musl")
	t.Setenv("SPEEDTEST_OOKLA_BINARY", testutil.BuildFakeSpeedtest(t))
	t.Setenv("SPEEDTEST_OOKLA_ARGS", "[]")

	loop, logs := startReplayLoop(t, cfg)
	if err := loop.Run(t.Context()); err != nil {
		t.Fatalf("scheduled synthetic measurement: %v", err)
	}
	ids := replaySpooledIDs(t, loop, []bool{false})
	record := replayDiagnostics(t, logs, ids)[0]
	if record["cliVersion"] != "1.2.0.84" || record["cliVersionSource"] != "local_executable" {
		t.Fatalf("diagnostic version and source = %q, %v", record["cliVersion"], record["cliVersionSource"])
	}
	results := diagnosticWireResults(t, loop)
	saveDiagnosticResult(t, ctx, &agentapi.Postgres{Pool: pool}, results[0], false)
	assertStoredOutcome(t, ctx, pool, record, false)

	content, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	if len(lines) != 2 || lines[0] == lines[1] || !strings.Contains(string(content), "--version\n") ||
		!strings.Contains(string(content), "--measure\n") {
		t.Fatalf("wrapper calls = %q, want one version and one measurement", lines)
	}
}
