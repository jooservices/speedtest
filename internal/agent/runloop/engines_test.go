package runloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentconfig "github.com/jooservices/speedtest/internal/agent/config"
	"github.com/jooservices/speedtest/internal/agent/control"
	"github.com/jooservices/speedtest/internal/agent/engine"
	"github.com/jooservices/speedtest/internal/agent/netpath"
	"github.com/jooservices/speedtest/internal/agent/sched"
	"github.com/jooservices/speedtest/internal/agent/testutil"
)

// Exact argv ("$*") the real Ookla engine passes with its default flags.
const (
	automaticArgv = "--accept-license --accept-gdpr -f json"
	pinnedArgv    = automaticArgv + " --server-id 54321"
)

type pinnedFailureEngine struct{ calls []engine.Options }

func (e *pinnedFailureEngine) Run(_ context.Context, options engine.Options) (engine.Result, error) {
	e.calls = append(e.calls, options)
	if options.ServerID > 0 {
		return engine.Result{}, &engine.RunError{Class: engine.ServerUnavailable}
	}
	return engine.Result{ExternalIP: "198.51.100.7"}, nil
}

type serverListingEngine struct {
	options engine.Options
	servers []engine.ServerOption
	err     error
}

func (*serverListingEngine) Run(context.Context, engine.Options) (engine.Result, error) {
	return engine.Result{}, nil
}

func (e *serverListingEngine) ListServers(_ context.Context, options engine.Options) ([]engine.ServerOption, error) {
	e.options = options
	return e.servers, e.err
}

func TestAC4PinnedServerFailureRetriesAutomaticallyWithWarning(t *testing.T) {
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"ip":"198.51.100.7"}}`))
	}))
	defer center.Close()
	measurement := &pinnedFailureEngine{}
	runner, err := netpath.NewRunner(measurement, center.URL, "test-token", netpath.Binding{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runWithServerFallbackForEngine(t.Context(), runner, 54321, engine.DefaultTimeout, true)
	if err != nil || len(measurement.calls) != 2 || measurement.calls[0].ServerID != 54321 || measurement.calls[1].ServerID != 0 {
		t.Fatalf("fallback calls=%+v err=%v", measurement.calls, err)
	}
	if result.Measurement.ExternalIP != "198.51.100.7" || result.PublicIP != "198.51.100.7" || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "automatically") {
		t.Fatalf("fallback result=%+v", result)
	}
}

type endpointFallbackEngine struct{}

func (endpointFallbackEngine) Run(_ context.Context, options engine.Options) (engine.Result, error) {
	if options.ServerID > 0 {
		return engine.Result{}, &engine.RunError{Class: engine.ServerUnavailable}
	}
	return engine.Result{ExternalIP: "198.51.100.7", Server: &engine.Server{
		Name: "Second endpoint", Host: "shared.example.test", Endpoint: "https://shared.example.test/b",
	}}, nil
}

func (endpointFallbackEngine) ListServers(context.Context, engine.Options) ([]engine.ServerOption, error) {
	return []engine.ServerOption{
		{ID: 51, Name: "First endpoint", Host: "shared.example.test", Endpoint: "https://shared.example.test/a"},
		{ID: 52, Name: "Second endpoint", Host: "shared.example.test", Endpoint: "https://shared.example.test/b"},
	}, nil
}

func TestAC4PinnedFallbackResolvesServerByFullEndpoint(t *testing.T) {
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"ip":"198.51.100.7"}}`))
	}))
	defer center.Close()
	runner, err := netpath.NewRunner(endpointFallbackEngine{}, center.URL, "test-token", netpath.Binding{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runWithServerFallbackForEngine(t.Context(), runner, 99, engine.DefaultTimeout, true)
	if err != nil || out.Measurement.Server == nil || out.Measurement.Server.ID != 52 || out.Measurement.Server.Endpoint != "https://shared.example.test/b" {
		t.Fatalf("fallback identity=%+v err=%v", out.Measurement.Server, err)
	}
}

func TestPinnedServerFallbackIsLimitedToUnavailableFailures(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		class engine.ErrorClass
		id    int64
		want  bool
	}{{engine.ServerUnavailable, 12, true}, {engine.NoRoute, 12, true}, {engine.Timeout, 12, true}, {engine.ServerUnavailable, 0, false}} {
		if got := retryAutomaticServer(ctx, &engine.RunError{Class: tc.class}, tc.id); got != tc.want {
			t.Errorf("retryAutomaticServer(%s,%d)=%v", tc.class, tc.id, got)
		}
	}
	if retryAutomaticServer(ctx, nil, 12) || retryAutomaticServer(ctx, errors.New("network failure"), 12) {
		t.Fatal("retried without a server availability error")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if retryAutomaticServer(canceled, &engine.RunError{Class: engine.Timeout}, 12) {
		t.Fatal("retried after caller cancellation")
	}
}

// This independent test reports the timeout only after argv is stored, so both
// real CLI invocations are always logged and are checked exactly, in order.
func TestAC4PinnedServerCLIReportedTimeoutRetriesAutomatically(t *testing.T) {
	fixture, err := filepath.Abs("../engine/testdata/legacy.json")
	if err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(t.TempDir(), "args.log")
	script := "#!/bin/sh\n[ \"$*\" = --version ] && exit 1\necho \"$*\" >> " + shellQuote(argsLog) + "\ncase \"$*\" in\n*'--server-id 54321'*) echo 'Operation timed out' >&2; exit 1;;\n*) cat " + shellQuote(fixture) + ";;\nesac\n"
	runner, closeCenter := newOoklaFallbackRunner(t, writeFallbackEngine(t, script), time.Second)
	defer closeCenter()
	out, err := runWithServerFallbackForEngine(t.Context(), runner, 54321, 250*time.Millisecond, false)
	if err != nil || out.Measurement.Server == nil || out.Measurement.Server.ID != 37471 || !strings.Contains(strings.Join(out.Warnings, " "), "automatically") {
		t.Fatalf("CLI timeout did not fall back: result=%+v err=%v", out, err)
	}
	if got := fallbackArgvLines(t, argsLog); !reflect.DeepEqual(got, []string{pinnedArgv, automaticArgv}) {
		t.Fatalf("engine argv=%q, want pinned %q then automatic %q", got, pinnedArgv, automaticArgv)
	}
}

func TestPinnedServerEngineTimeoutRetriesWithBoundedAutomaticRun(t *testing.T) {
	t.Run("AC4 live engine fallback", testPinnedServerEngineTimeoutRetriesWithBoundedAutomaticRun)
}

// fallbackRecordingEngine records each engine call and the pinned deadline it receives.
// It leaves the pinned engine timeout untouched and sets 250 ms only for the automatic retry.
type fallbackRecordingEngine struct {
	engine.Engine
	calls          []engine.Options
	errs           []error
	pinnedDeadline time.Time
}

func (e *fallbackRecordingEngine) Run(ctx context.Context, options engine.Options) (engine.Result, error) {
	if options.ServerID == 0 {
		options.Timeout = 250 * time.Millisecond
	} else {
		e.pinnedDeadline, _ = ctx.Deadline()
	}
	result, err := e.Engine.Run(ctx, options)
	e.calls = append(e.calls, options)
	e.errs = append(e.errs, err)
	return result, err
}

func testPinnedServerEngineTimeoutRetriesWithBoundedAutomaticRun(t *testing.T) {
	fixture, err := os.ReadFile("../engine/testdata/legacy.json")
	if err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(t.TempDir(), "args.log")
	script := "#!/bin/sh\n[ \"$*\" = --version ] && exit 1\necho \"$*\" >> " + shellQuote(argsLog) + "\ncase \"$*\" in\n*'--server-id 54321'*) exec sleep 1;;\n*) printf '%s\\n' " + shellQuote(string(fixture)) + ";;\nesac\n"
	measurement, err := engine.NewOokla(engine.Config{Binary: writeFallbackEngine(t, script), Timeout: 25 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	recorder := &fallbackRecordingEngine{Engine: measurement}
	runner, closeCenter := newFallbackRunner(t, recorder)
	defer closeCenter()
	out, err := runWithServerFallbackForEngine(t.Context(), runner, 54321, 250*time.Millisecond, false)
	t.Run("AC1 pinned process timed out before automatic success", func(t *testing.T) {
		if len(recorder.calls) != 2 || recorder.calls[0].ServerID != 54321 || recorder.calls[1].ServerID != 0 {
			t.Fatalf("engine calls=%+v, want pinned 54321 then automatic", recorder.calls)
		}
		var runErr *engine.RunError
		pinnedErr := recorder.errs[0]
		if !errors.As(pinnedErr, &runErr) || runErr.Class != engine.Timeout || !errors.Is(pinnedErr, context.DeadlineExceeded) {
			t.Fatalf("pinned error=%v, want engine.Timeout wrapping context.DeadlineExceeded", pinnedErr)
		}
		if recorder.errs[1] != nil {
			t.Fatalf("automatic error=%v, want success", recorder.errs[1])
		}
	})
	t.Run("AC2", func(t *testing.T) {
		if err != nil || out.Measurement.Server == nil || out.Measurement.Server.ID != 37471 || !strings.Contains(strings.Join(out.Warnings, " "), "automatically") {
			t.Fatalf("timed-out pinned run did not fall back: result=%+v err=%v", out, err)
		}
	})
	t.Run("AC3", func(t *testing.T) {
		// The engine-call boundary (AC1) proves the pinned attempt happened. Its
		// shell is killed at the 25ms deadline and may die before logging, so the
		// pinned line is optional; the finished automatic run's line is required.
		want := []string{pinnedArgv, automaticArgv}
		lines := fallbackArgvLines(t, argsLog)
		if len(lines) == 1 {
			want = want[1:]
		}
		if !reflect.DeepEqual(lines, want) {
			t.Fatalf("engine argv=%q, want optional pinned %q then automatic %q without --server-id", lines, pinnedArgv, automaticArgv)
		}
	})
}

// The caller deadline expires while the real pinned CLI subprocess is still
// starting or sleeping, so the test never reads files the shell may not have
// written. The engine wrapper counts real calls instead.
func TestAC4PinnedServerTimeoutDoesNotRetryCallerDeadline(t *testing.T) {
	binary := writeFallbackEngine(t, "#!/bin/sh\nexec sleep 1\n")
	measurement, err := engine.NewOokla(engine.Config{Binary: binary, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	recorder := &fallbackRecordingEngine{Engine: measurement}
	runner, closeCenter := newFallbackRunner(t, recorder)
	defer closeCenter()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	wantDeadline, _ := ctx.Deadline()
	_, err = runWithServerFallbackForEngine(ctx, runner, 54321, 250*time.Millisecond, false)
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("caller context error=%v, want deadline exceeded", ctx.Err())
	}
	var runErr *engine.RunError
	if !errors.As(err, &runErr) || runErr.Class != engine.Timeout {
		t.Fatalf("caller deadline error=%v, want engine timeout", err)
	}
	if len(recorder.calls) != 1 || recorder.calls[0].ServerID != 54321 || recorder.calls[0].Timeout != 0 {
		t.Fatalf("engine calls=%+v, want exactly one pinned call for 54321 with Timeout 0 and no automatic retry", recorder.calls)
	}
	if !recorder.pinnedDeadline.Equal(wantDeadline) {
		t.Fatalf("pinned call deadline=%v, want caller deadline %v", recorder.pinnedDeadline, wantDeadline)
	}
}

func TestAC4AutomaticRetryHasItsOwnDeadline(t *testing.T) {
	argsLog := filepath.Join(t.TempDir(), "args.log")
	script := "#!/bin/sh\n[ \"$*\" = --version ] && exit 1\necho \"$*\" >> " + shellQuote(argsLog) + "\ncase \"$*\" in\n*'--server-id 54321'*) echo 'server unavailable' >&2; exit 1;;\n*) exec sleep 1;;\nesac\n"
	runner, closeCenter := newOoklaFallbackRunner(t, writeFallbackEngine(t, script), time.Second)
	defer closeCenter()
	started := time.Now()
	_, err := runWithServerFallbackForEngine(t.Context(), runner, 54321, 100*time.Millisecond, false)
	var runErr *engine.RunError
	if !errors.As(err, &runErr) || runErr.Class != engine.Timeout || time.Since(started) > time.Second {
		t.Fatalf("automatic run exceeded its own deadline: err=%v elapsed=%s", err, time.Since(started))
	}
	if got := strings.Count(readFallbackArgs(t, argsLog), "\n"); got != 2 {
		t.Fatalf("engine invocations=%d, want one pinned attempt and one bounded retry", got)
	}
}

func writeFallbackEngine(t *testing.T, script string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "speedtest")
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary
}

func newOoklaFallbackRunner(t *testing.T, binary string, timeout time.Duration) (*netpath.Runner, func()) {
	t.Helper()
	measurement, err := engine.NewOokla(engine.Config{Binary: binary, Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return newFallbackRunner(t, measurement)
}

func newFallbackRunner(t *testing.T, measurement engine.Engine) (*netpath.Runner, func()) {
	t.Helper()
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"ip":"198.51.100.7"}}`))
	}))
	runner, err := netpath.NewRunner(measurement, center.URL, "test-token", netpath.Binding{})
	if err != nil {
		center.Close()
		t.Fatal(err)
	}
	return runner, center.Close
}

func readFallbackArgs(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fallbackArgvLines returns the logged argv lines in order, or nil for an empty log.
func fallbackArgvLines(t *testing.T, path string) []string {
	t.Helper()
	data := strings.TrimSuffix(readFallbackArgs(t, path), "\n")
	if data == "" {
		return nil
	}
	return strings.Split(data, "\n")
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func TestListServersUsesConfiguredEngineAndNodeBinding(t *testing.T) {
	wantServers := []engine.ServerOption{{ID: 12, Name: "Test", City: "Hanoi"}}
	for _, tc := range []struct {
		name    string
		binding netpath.Binding
		wantIP  string
	}{
		{name: "default route"},
		{name: "source IP", binding: netpath.Binding{SourceIP: "127.0.0.1"}, wantIP: "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lister := &serverListingEngine{servers: wantServers}
			loop := &Loop{engineConfigs: map[string]measurementConfig{"ookla": {engine: lister, binding: tc.binding}}}
			got, err := loop.listServers(t.Context(), "ookla")
			if err != nil || !reflect.DeepEqual(got, wantServers) || lister.options.SourceIP != tc.wantIP {
				t.Fatalf("servers=%+v options=%+v err=%v", got, lister.options, err)
			}
		})
	}
}

func TestListServersRejectsUnsupportedEngineListerAndBinding(t *testing.T) {
	loop := &Loop{}
	if _, err := loop.listServers(t.Context(), "unknown"); err == nil {
		t.Fatal("accepted unsupported engine")
	}
	loop.engineConfigs = map[string]measurementConfig{"ookla": {engine: &pinnedFailureEngine{}}}
	if _, err := loop.listServers(t.Context(), "ookla"); err == nil {
		t.Fatal("accepted engine without server discovery")
	}
	loop.engineConfigs["ookla"] = measurementConfig{engine: &serverListingEngine{}, binding: netpath.Binding{Interface: "interface-does-not-exist"}}
	if _, err := loop.listServers(t.Context(), "ookla"); err == nil {
		t.Fatal("accepted unavailable network interface")
	}
}

func TestListServersBuildsConfiguredEngineFromEnvironment(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "speedtest")
	script := "#!/bin/sh\ncat <<'SERVERS'\n{\"servers\":[{\"id\":12,\"name\":\"Test server\",\"location\":\"Hanoi\",\"sponsor\":\"Test ISP\",\"host\":\"test.example\",\"distance\":5.5}]}\nSERVERS\n"
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_OOKLA_BINARY", binary)
	t.Setenv("SPEEDTEST_OOKLA_ARGS", "[]")
	t.Setenv("SPEEDTEST_OOKLA_TIMEOUT", "1s")
	loop := &Loop{}
	servers, err := loop.listServers(t.Context(), "ookla")
	if err != nil || len(servers) != 1 || servers[0].ID != 12 || servers[0].DistanceKM == nil || *servers[0].DistanceKM != 5.5 {
		t.Fatalf("servers=%+v err=%v", servers, err)
	}
}

func TestConfiguredServerAcceptsOnlyAutomaticOrPositiveIDs(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
		bad  bool
	}{
		{raw: `"auto"`},
		{raw: `12`, want: 12},
		{raw: `0`, bad: true},
		{raw: `-1`, bad: true},
		{raw: `"12"`, bad: true},
		{raw: `true`, bad: true},
		{raw: `{`, bad: true},
	} {
		got, err := configuredServer(json.RawMessage(tc.raw))
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("configuredServer(%s) = %d, %v", tc.raw, got, err)
		}
	}
}

func TestInstalledEnginesUsesExecutableCapabilities(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "cli")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_OOKLA_BINARY", binary)
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", binary)
	if got := installedEngines(); !reflect.DeepEqual(got, []string{"ookla", "librespeed"}) {
		t.Fatal(got)
	}
	t.Setenv("SPEEDTEST_OOKLA_BINARY", filepath.Join(dir, "missing"))
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", filepath.Join(dir, "missing"))
	if got := installedEngines(); len(got) != 0 {
		t.Fatal(got)
	}
	t.Setenv("SPEEDTEST_OOKLA_TIMEOUT", "bad")
	t.Setenv("SPEEDTEST_LIBRESPEED_TIMEOUT", "bad")
	if got := installedEngines(); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestConfiguredEnginesKeepIndependentSchedules(t *testing.T) {
	cfg := measurementConfig{name: "ookla", threads: 4}
	base := sched.Schedule{Interval: 30 * time.Minute, Enabled: true}
	inputs := []control.ScheduleInput{{Engine: "ookla", Interval: 30, Enabled: true, ServerID: json.RawMessage(`54321`)}, {Engine: "librespeed", Interval: 60, Offset: 5, Enabled: true, ServerID: json.RawMessage(`"auto"`)}}
	configs, schedules, err := configuredEngines(inputs, cfg, base)
	if err != nil || len(configs) != 2 || len(schedules) != 2 || schedules[1].Interval != time.Hour || schedules[1].Offset != 5*time.Minute || configs["librespeed"].name != "librespeed" || configs["ookla"].server != 54321 || configs["librespeed"].server != 0 {
		t.Fatal(configs, schedules, err)
	}
	for _, input := range [][]control.ScheduleInput{{{Engine: "bad"}}, {{Engine: "ookla", Interval: 30}, {Engine: "ookla", Interval: 30}}, {{Engine: "ookla", Interval: 0}}} {
		if _, _, err := configuredEngines(input, cfg, base); err == nil {
			t.Fatal("accepted", input)
		}
	}
	t.Setenv("SPEEDTEST_LIBRESPEED_TIMEOUT", "bad")
	if _, _, err := configuredEngines(inputs, cfg, base); err == nil {
		t.Fatal("accepted invalid engine config")
	}
}

func freshLibreReport(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../engine/testdata/librespeed.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]any
	if err = json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	fixture["timestamp"] = time.Now().UTC().Format(time.RFC3339)
	data, _ = json.Marshal(fixture)
	return string(data)
}

func TestScheduledEngineProcessesTagDurableResults(t *testing.T) {
	cfg := bootstrap(t)
	data := freshLibreReport(t)
	path := filepath.Join(t.TempDir(), "libre")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat <<'RESULT'\n"+data+"\nRESULT\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", path)
	center := testutil.NewCenter()
	defer center.Close()
	loop, err := New(cfg, parseURL(t, center.URL), "test-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	remote := control.AgentConfig{Engine: "ookla", ServerSelectionSnapshots: true, Schedules: []control.ScheduleInput{{Engine: "ookla", Interval: 30, Enabled: true}, {Engine: "librespeed", Interval: 60, Enabled: true}}}
	if err = loop.applyConfig(remote, sched.Schedule{Interval: 30 * time.Minute, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ookla", "librespeed"} {
		if err = loop.RunEngine(t.Context(), name); err != nil {
			t.Fatal(name, err)
		}
	}
	verifyScheduledResults(t, loop)
	if err = loop.RunEngine(t.Context(), "removed"); err == nil {
		t.Fatal("removed schedule executed")
	}
}

func verifyScheduledResults(t *testing.T, loop *Loop) {
	t.Helper()
	rows, err := loop.spool.Peek(10)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	engines := map[string]bool{}
	for _, row := range rows {
		engines[row.Engine] = true
		if !row.ServerSelectionKnown || row.PinnedServerID != nil {
			t.Fatalf("automatic selection snapshot=%+v", row)
		}
		wire, _ := json.Marshal(row)
		var parsed map[string]any
		if err = json.Unmarshal(wire, &parsed); err != nil || parsed["engine"] != row.Engine || parsed["serverSelectionKnown"] != true {
			t.Fatal(parsed, err)
		}
	}
	if !reflect.DeepEqual(engines, map[string]bool{"ookla": true, "librespeed": true}) {
		t.Fatal(engines)
	}
}

// TestAC4LibreSpeedOnlyRestart exercises the controller and actual CLI invocation
// with no other executable on PATH and a loopback-only server list.
func TestAC4LibreSpeedOnlyRestart(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("name: node\nengine: librespeed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := agentconfig.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	fixture := freshLibreReport(t)
	bin := filepath.Join(dir, "librespeed-cli")
	script := `#!/bin/sh
echo "$*" >> "$INVOCATIONS"
[ "$*" = "--json --concurrent 4 --server-json http://127.0.0.1:9091/fixture" ] || exit 1
/bin/cat <<'REPORT'
[` + fixture + `]
REPORT
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INVOCATIONS", filepath.Join(dir, "calls"))
	t.Setenv("SPEEDTEST_SPOOL_DIR", filepath.Join(dir, "spool"))
	t.Setenv("SPEEDTEST_LIBRESPEED_SERVER_JSON", "http://127.0.0.1:9091/fixture")
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", "")
	t.Setenv("SPEEDTEST_OOKLA_BINARY", "")
	t.Setenv("PATH", dir)
	center := testutil.NewCenter(testutil.WithCommands(testutil.Command{ID: "early", Type: "run_now"}, testutil.Command{ID: "early-resume", Type: "resume"}))
	defer center.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/agent/config" {
			_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"engine":"ookla","schedule":{"interval":60,"enabled":true}}}`))
			return
		}
		center.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	for i := 0; i < 2; i++ {
		verifyLibreBoot(t, cfg, proxy.URL, i)
	}
}

func verifyLibreBoot(t *testing.T, cfg agentconfig.Config, url string, attempt int) {
	t.Helper()
	var logs strings.Builder
	loop, err := New(cfg, parseURL(t, url), "test-node-credential", "test", slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	if got := installedEngines(); !reflect.DeepEqual(got, []string{"librespeed"}) {
		t.Fatal(got)
	}
	loop.Controller.Once(t.Context())
	loop.Controller.Once(t.Context())
	if loop.Scheduler.Schedule().Enabled || len(loop.commands) > 0 || strings.Count(logs.String(), "enable an installed engine") != 1 {
		t.Fatalf("unsafe startup %s", logs.String())
	}
	if _, err := os.Stat(os.Getenv("INVOCATIONS")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected CLI invocation")
	}
	if attempt == 0 {
		return
	}
	schedule := control.ScheduleInput{Engine: "librespeed", Interval: 60, Enabled: true}
	if err := loop.applyConfig(control.AgentConfig{Engine: "librespeed", Schedules: []control.ScheduleInput{schedule}}, sched.Schedule{Interval: time.Hour, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := loop.RunEngine(t.Context(), "librespeed"); err != nil {
		t.Fatal(err)
	}
	verifyLibreResult(t, loop)
}

func verifyLibreResult(t *testing.T, loop *Loop) {
	t.Helper()
	rows, err := loop.spool.Peek(2)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 stored result, got %d (%v)", len(rows), err)
	}
	if rows[0].Engine != "librespeed" || rows[0].Loss != nil || rows[0].Status != "ok" {
		t.Fatal("wrong engine, loss or status")
	}
}

func TestAC3LegacyLocalOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.yaml")
	if err := os.WriteFile(path, []byte("name: legacy\nengine: speedtestcli\ninterval: 45m\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := agentconfig.Load(path)
	if err != nil || cfg.Interval != 45*time.Minute {
		t.Fatal("could not load legacy config", err)
	}
	if _, err = cfg.NewEngine(); err != nil {
		t.Fatal(err)
	}
	if engine.Installed("speedtestcli") {
		t.Fatal("local adapter advertised as fleet")
	}
	if _, err = New(cfg, parseURL(t, "http://127.0.0.1:1"), "credential", "test", quietLogger()); err == nil || !strings.Contains(err.Error(), "local only") {
		t.Fatal(err)
	}
}

func TestAC4MissingSecondaryKeepsPrimary(t *testing.T) {
	cfg := bootstrap(t)
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", filepath.Join(t.TempDir(), "missing"))
	loop, err := New(cfg, parseURL(t, "http://127.0.0.1:1"), "credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	remote := control.AgentConfig{Engine: "ookla", Schedules: []control.ScheduleInput{{Engine: "ookla", Interval: 30, Enabled: true}, {Engine: "librespeed", Interval: 60, Enabled: true}}}
	sch := sched.Schedule{Interval: 30 * time.Minute, Enabled: true}
	if err := loop.applyConfig(remote, sch); err != nil {
		t.Fatal(err)
	}
	if !loop.Scheduler.Schedule().Enabled || len(loop.engineConfigs) != 1 || loop.engineConfigs["ookla"].name != "ookla" {
		t.Fatal("missing secondary held the primary")
	}
	remote.Schedules[0].Enabled = false
	sch.Enabled = false
	if err := loop.applyConfig(remote, sch); err != nil || loop.Scheduler.Schedule().Enabled {
		t.Fatal("disabled primary reactivated", err)
	}
}

func TestAC4UnavailableCommandsAreTerminal(t *testing.T) {
	cfg := bootstrap(t)
	t.Setenv("SPEEDTEST_OOKLA_BINARY", filepath.Join(t.TempDir(), "missing"))
	center := testutil.NewCenter(testutil.WithCommands(
		testutil.Command{ID: "manual", Type: "run_now"},
		testutil.Command{ID: "resume", Type: "resume"},
		testutil.Command{ID: "config", Type: "update_config"},
	))
	defer center.Close()
	loop, err := New(cfg, parseURL(t, center.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	loop.Controller.Once(t.Context())
	loop.Controller.Once(t.Context())
	acks := center.Acks()
	if len(acks) != 3 {
		t.Fatalf("expected 3 terminal acks, got %d", len(acks))
	}
	for _, entry := range acks {
		if entry.Ack.Status != "failed" || entry.Ack.Error == nil || !strings.Contains(*entry.Ack.Error, "engine") {
			t.Fatal("missing engine remedy", entry.Ack.Status)
		}
	}
	if len(loop.commands) != 0 || loop.Scheduler.Schedule().Enabled {
		t.Fatal("unavailable test started")
	}
}

func TestAC4ColdRestartRequiresTrustedSchedule(t *testing.T) {
	cfg := bootstrap(t)
	cfg.Interval = 15 * time.Minute
	center := testutil.NewCenter()
	defer center.Close()
	var offline atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		center.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	var logs strings.Builder
	open := func() *Loop {
		l, err := New(cfg, parseURL(t, proxy.URL), "test-node-credential", "test", slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	loop := open()
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
	offline.Store(true)
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
	if err := loop.Close(); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	loop = open()
	defer func() { _ = loop.Close() }()
	loop.Controller.Once(t.Context())
	if loop.Scheduler.Schedule().Enabled || len(center.Results()) > 0 {
		t.Fatal("untrusted bootstrap schedule ran")
	}
	t.Log("Warm outage retained 30m center schedule. Cold restart held 15m local bootstrap.")
	if !strings.Contains(logs.String(), "waiting for the first valid center schedule") {
		t.Errorf("missing cold-start diagnosis %s", logs.String())
	}
	offline.Store(false)
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
}

func verifyCenterTimer(t *testing.T, loop *Loop) {
	t.Helper()
	sch := loop.Scheduler.Schedule()
	if !sch.Enabled || sch.Interval != 30*time.Minute {
		t.Fatalf("expected active 30m center schedule, got %+v", sch)
	}
}

func TestAC4ConditionalConfigRechecksInstalledEngines(t *testing.T) {
	cfg := bootstrap(t)
	binary := os.Getenv("SPEEDTEST_OOKLA_BINARY")
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", binary)
	center := testutil.NewCenter()
	defer center.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/config" {
			center.Server.Config.Handler.ServeHTTP(w, r)
			return
		}
		w.Header().Set("ETag", `"fixed"`)
		if r.Header.Get("If-None-Match") == `"fixed"` {
			w.WriteHeader(304)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"engine":"ookla","schedule":{"interval":30,"enabled":true},"schedules":[{"engine":"ookla","interval":30,"enabled":true},{"engine":"librespeed","interval":60,"enabled":true}]}}`))
	}))
	defer proxy.Close()
	loop, err := New(cfg, parseURL(t, proxy.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	for _, step := range []struct {
		path  string
		count int
	}{{binary, 2}, {missing, 1}, {binary, 2}} {
		t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", step.path)
		loop.Controller.Once(t.Context())
		verifyCenterTimer(t, loop)
		if got := len(loop.engineConfigs); got != step.count {
			t.Fatalf("got %d runnable engines, expected %d", got, step.count)
		}
	}
	loop.Scheduler.Pause()
	loop.Controller.Once(t.Context())
	if loop.Scheduler.Schedule().Enabled {
		t.Fatal("unchanged center schedule resumed paused node")
	}
}

func TestAC4ConfigSnapshotsEnginesBeforeApply(t *testing.T) {
	cfg := bootstrap(t)
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", os.Getenv("SPEEDTEST_OOKLA_BINARY"))
	center := testutil.NewCenter()
	defer center.Close()
	proxy := fixedConfigProxy(center.Server.Config.Handler)
	defer proxy.Close()
	loop, err := New(cfg, parseURL(t, proxy.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	loop.Controller.ApplyConfig = func(remote control.AgentConfig, sch sched.Schedule) error {
		err := loop.applyConfig(remote, sch)
		t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", filepath.Join(t.TempDir(), "missing"))
		return err
	}
	loop.Controller.Once(t.Context())
	if len(loop.engineConfigs) != 2 {
		t.Fatal("expected both engines before the CLI was removed")
	}
	loop.Controller.ApplyConfig = loop.applyConfig
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
	if len(loop.engineConfigs) != 1 {
		t.Fatal("304 missed a CLI removed during apply")
	}
}

func TestAC4ApplyFiltersWithControllerEngineSnapshot(t *testing.T) {
	cfg := bootstrap(t)
	binary := os.Getenv("SPEEDTEST_OOKLA_BINARY")
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", binary)
	center := testutil.NewCenter()
	defer center.Close()
	proxy := fixedConfigProxy(center.Server.Config.Handler)
	defer proxy.Close()
	loop, err := New(cfg, parseURL(t, proxy.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	applies := 0
	// Present at the controller snapshot, absent during apply, present again before the next poll.
	loop.Controller.ApplyConfig = func(remote control.AgentConfig, sch sched.Schedule) error {
		applies++
		t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", missing)
		err := loop.applyConfig(remote, sch)
		t.Setenv("SPEEDTEST_LIBRESPEED_BINARY", binary)
		return err
	}
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
	if len(loop.engineConfigs) != 2 {
		t.Fatalf("apply filtered with a second probe: got %d runnable engines, expected 2", len(loop.engineConfigs))
	}
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
	if applies != 1 {
		t.Fatalf("unchanged 304 with unchanged engines reapplied %d times", applies)
	}
	if len(loop.engineConfigs) != 2 {
		t.Fatalf("304 left secondary missing: got %d runnable engines, expected 2", len(loop.engineConfigs))
	}
}

func fixedConfigProxy(next http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/config" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("ETag", `"fixed"`)
		if r.Header.Get("If-None-Match") == `"fixed"` {
			w.WriteHeader(304)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"code":200,"data":{"engine":"ookla","schedule":{"interval":30,"enabled":true},"schedules":[{"engine":"ookla","interval":30,"enabled":true},{"engine":"librespeed","interval":60,"enabled":true}]}}`))
	}))
}

func TestAC4HeldManualRunNeverUsesPreviousProvider(t *testing.T) {
	cfg := bootstrap(t)
	binary := os.Getenv("SPEEDTEST_OOKLA_BINARY")
	center := testutil.NewCenter()
	defer center.Close()
	loop, err := New(cfg, parseURL(t, center.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	remote := control.AgentConfig{Engine: "ookla", Schedules: []control.ScheduleInput{{Engine: "ookla", Interval: 30, Enabled: true}}}
	sch := sched.Schedule{Interval: 30 * time.Minute, Enabled: true}
	if err := loop.applyConfig(remote, sch); err != nil {
		t.Fatal(err)
	}
	queueCommand(loop, "held")
	t.Setenv("SPEEDTEST_OOKLA_BINARY", filepath.Join(t.TempDir(), "missing"))
	if err := loop.applyConfig(remote, sch); !errors.Is(err, control.ErrEngineUnavailable) {
		t.Fatal("missing primary accepted", err)
	}
	if err := loop.RunCommand(t.Context(), "held"); err != nil {
		t.Fatal(err)
	}
	if err := loop.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	verifyHeldFailure(t, loop, "held")
	if rows, _ := loop.spool.Peek(1); len(rows) != 0 {
		t.Fatal("held primary ran the previous provider")
	}
	verifyRepairedPrimaryRuns(t, loop, remote, sch, binary)
	verifyHeldFailure(t, loop, "held")
	verifyForwardOnly(t, loop)
}

func verifyRepairedPrimaryRuns(t *testing.T, loop *Loop, remote control.AgentConfig, sch sched.Schedule, binary string) {
	t.Helper()
	t.Setenv("SPEEDTEST_OOKLA_BINARY", binary)
	if err := loop.applyConfig(remote, sch); err != nil {
		t.Fatal(err)
	}
	queueCommand(loop, "next")
	if err := loop.RunCommand(t.Context(), "next"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := loop.spool.Peek(2); len(rows) != 1 || loop.commands["next"].Result == "" {
		t.Fatal("repaired primary did not run")
	}
}

func queueCommand(loop *Loop, id string) {
	loop.mu.Lock()
	defer loop.mu.Unlock()
	loop.commands[id] = commandState{Ack: control.CommandAck{Status: "running", Phase: "queued"}}
}

func verifyHeldFailure(t *testing.T, loop *Loop, id string) {
	t.Helper()
	saved, err := loop.spool.Commands()
	if err != nil {
		t.Fatal(err)
	}
	var state commandState
	if err := json.Unmarshal(saved[id], &state); err != nil {
		t.Fatal(err)
	}
	for _, ack := range []control.CommandAck{state.Ack, loop.commands[id].Ack} {
		if ack.Status != "failed" || ack.Pct != 100 || !mentions(ack.Error, "engine") {
			t.Fatalf("held command not failed durably: %+v", ack)
		}
	}
}

func verifyForwardOnly(t *testing.T, loop *Loop) {
	t.Helper()
	loop.mu.Lock()
	before := loop.commands["next"].Ack.Pct
	loop.progress("next", "queued", 0)
	loop.progress("held", "testing", 20)
	next, held := loop.commands["next"].Ack, loop.commands["held"].Ack
	loop.mu.Unlock()
	if before < 20 || next.Pct != before || held.Status != "failed" {
		t.Fatal("command progress regressed or reopened")
	}
}

func mentions(detail *string, text string) bool {
	return detail != nil && strings.Contains(*detail, text)
}

func TestAC4RedeliveryAfterRestartUsesJournal(t *testing.T) {
	cfg := bootstrap(t)
	binary := os.Getenv("SPEEDTEST_OOKLA_BINARY")
	t.Setenv("SPEEDTEST_OOKLA_BINARY", filepath.Join(t.TempDir(), "missing"))
	center := testutil.NewCenter(testutil.WithCommands(
		testutil.Command{ID: "done", Type: "run_now"},
		testutil.Command{ID: "started", Type: "run_now"},
	))
	defer center.Close()
	open := func() *Loop {
		l, err := New(cfg, parseURL(t, center.URL), "test-node-credential", "test", quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	loop := open()
	journal := map[string]commandState{
		"done":    {Result: "result-1", Ack: control.CommandAck{Status: "succeeded", Phase: "done", Pct: 100}},
		"started": {Ack: control.CommandAck{Status: "running", Phase: "testing", Pct: 20}},
	}
	for id, state := range journal {
		data, _ := json.Marshal(state)
		if err := loop.spool.SaveCommand(id, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := loop.Close(); err != nil {
		t.Fatal(err)
	}
	loop = open()
	defer func() { _ = loop.Close() }()
	loop.Controller.Once(t.Context())
	verifyJournaledAcks(t, center.Acks())
	verifyHeldFailure(t, loop, "started")
	loop.Controller.Once(t.Context())
	verifyStableAcks(t, center.Acks(), "started")
	if len(center.Results()) > 0 || loop.Scheduler.Schedule().Enabled {
		t.Fatal("redelivery started work without a trusted schedule")
	}
	t.Setenv("SPEEDTEST_OOKLA_BINARY", binary)
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
	verifyRepairKeepsOutcomes(t, loop)
	verifyMonotonicAcks(t, center.Acks(), "started", 20)
	verifyStableAcks(t, center.Acks(), "started")
}

// verifyRepairKeepsOutcomes checks that repair neither reopens the durable
// held failure nor re-runs the committed result, while a fresh command is
// still accepted and claimed.
func verifyRepairKeepsOutcomes(t *testing.T, loop *Loop) {
	t.Helper()
	failed, _ := loop.journaledCommand("started")
	again := loop.command(t.Context(), control.Command{ID: "started", Type: "run_now"})
	if again.Status != "failed" || again.Pct != failed.Pct || again.Phase != failed.Phase || !mentions(again.Error, "engine") {
		t.Fatalf("durable held failure reopened after repair: %+v", again)
	}
	done := loop.command(t.Context(), control.Command{ID: "done", Type: "run_now"})
	if done.Status != "succeeded" || done.Pct != 100 {
		t.Fatalf("committed result was re-run: %+v", done)
	}
	fresh := loop.command(t.Context(), control.Command{ID: "fresh", Type: "run_now"})
	if _, claimed := loop.journaledCommand("fresh"); !claimed || fresh.Status != "running" {
		t.Fatalf("fresh command not accepted after repair: %+v", fresh)
	}
}

// verifyStableAcks checks that every acknowledgement for id repeats the first
// one, as the center requires for terminal commands.
func verifyStableAcks(t *testing.T, records []testutil.AckRecord, id string) {
	t.Helper()
	first := -1
	for i, record := range records {
		if record.CommandID != id {
			continue
		}
		if first < 0 {
			first = i
			continue
		}
		if !sameRecordAck(records[first], record) {
			t.Fatalf("ack for %q changed after it was terminal", id)
		}
	}
	if first < 0 {
		t.Fatalf("no ack for %q", id)
	}
}

func sameRecordAck(a, b testutil.AckRecord) bool {
	return a.Ack.Status == b.Ack.Status && a.Ack.Phase == b.Ack.Phase && a.Ack.Pct == b.Ack.Pct && sameDetail(a.Ack.Error, b.Ack.Error)
}

func sameDetail(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func TestAC4HeldRedeliveryFailsOnlyUnownedWork(t *testing.T) {
	cfg := bootstrap(t)
	center := testutil.NewCenter()
	defer center.Close()
	loop, err := New(cfg, parseURL(t, center.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	data, _ := json.Marshal(commandState{Ack: control.CommandAck{Status: "running", Phase: "testing", Pct: 20}})
	if err := loop.spool.SaveCommand("orphan", data); err != nil {
		t.Fatal(err)
	}
	queueCommand(loop, "live")
	if ack, known := loop.journaledCommand("orphan"); !known || ack.Status != "running" || ack.Pct != 20 {
		t.Fatalf("unheld restored command changed: %+v", ack)
	}
	loop.mu.Lock()
	loop.engineHeld = true
	loop.mu.Unlock()
	if ack, owned := loop.journaledCommand("live"); !owned || ack.Status != "running" {
		t.Fatalf("held redelivery raced an in-flight worker: %+v", ack)
	}
	first, _ := loop.journaledCommand("orphan")
	again, _ := loop.journaledCommand("orphan")
	verifyStableHeldFailure(t, first, again, 20)
	verifyHeldFailure(t, loop, "orphan")
	if rows, _ := loop.spool.Peek(1); len(rows) != 0 {
		t.Fatal("held redelivery ran a provider")
	}
}

// verifyStableHeldFailure checks that a held orphan failed without dropping
// below floor and that a repeated redelivery returns the same acknowledgement.
func verifyStableHeldFailure(t *testing.T, first, again control.CommandAck, floor float64) {
	t.Helper()
	if first.Status != "failed" || first.Pct < floor || again.Phase != first.Phase || again.Pct != first.Pct || !sameDetail(again.Error, first.Error) {
		t.Fatalf("held orphan not failed stably: first=%+v again=%+v", first, again)
	}
}

func TestAC4UntrustedRedeliveryFailsAfterOneConfigChance(t *testing.T) {
	cfg := bootstrap(t)
	center := testutil.NewCenter()
	defer center.Close()
	open := func() *Loop {
		l, err := New(cfg, parseURL(t, center.URL), "fixture", "test", quietLogger())
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	loop := open()
	data, _ := json.Marshal(commandState{Ack: control.CommandAck{Status: "running", Phase: "testing", Pct: 20}})
	if err := loop.spool.SaveCommand("orphan", data); err != nil {
		t.Fatal(err)
	}
	if ack, known := loop.journaledCommand("orphan"); !known || ack.Status != "running" || ack.Pct != 20 {
		t.Fatalf("first untrusted redelivery changed progress: %+v", ack)
	}
	verifyConfigChance(t, loop, "orphan")
	if err := loop.Close(); err != nil {
		t.Fatal(err)
	}
	loop = open()
	defer func() { _ = loop.Close() }()
	first, _ := loop.journaledCommand("orphan")
	again, _ := loop.journaledCommand("orphan")
	verifyStableHeldFailure(t, first, again, 20)
	verifyConfigFailure(t, loop, "orphan")
	if rows, _ := loop.spool.Peek(1); len(rows) != 0 || len(center.Results()) > 0 {
		t.Fatal("untrusted redelivery ran a provider")
	}
}

func savedCommand(t *testing.T, loop *Loop, id string) commandState {
	t.Helper()
	saved, err := loop.spool.Commands()
	if err != nil {
		t.Fatal(err)
	}
	var state commandState
	if err := json.Unmarshal(saved[id], &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// verifyConfigChance checks that the first untrusted redelivery journaled its
// one configuration chance without claiming the work, and that a trusted
// configuration still lets the command through for a retry.
func verifyConfigChance(t *testing.T, loop *Loop, id string) {
	t.Helper()
	state := savedCommand(t, loop, id)
	loop.mu.Lock()
	_, claimed := loop.commands[id]
	loop.mu.Unlock()
	if !state.ConfigPending || state.Ack.Status != "running" || state.Ack.Pct != 20 || claimed {
		t.Fatalf("configuration chance not journaled: %+v claimed=%v", state, claimed)
	}
	loop.mu.Lock()
	loop.engineConfigs = map[string]measurementConfig{}
	loop.mu.Unlock()
	_, known := loop.journaledCommand(id)
	loop.mu.Lock()
	loop.engineConfigs = nil
	loop.mu.Unlock()
	if known || savedCommand(t, loop, id).Ack.Status != "running" {
		t.Fatal("trusted configuration did not leave the command retryable")
	}
}

// verifyConfigFailure checks the durable and reported failure blames the
// configuration rather than a missing engine.
func verifyConfigFailure(t *testing.T, loop *Loop, id string) {
	t.Helper()
	loop.mu.Lock()
	owned := loop.commands[id].Ack
	loop.mu.Unlock()
	for _, ack := range []control.CommandAck{savedCommand(t, loop, id).Ack, owned} {
		if ack.Status != "failed" || ack.Pct != 100 || !mentions(ack.Error, "Configuration unavailable") || mentions(ack.Error, "Engine") || mentions(ack.Error, "engine") {
			t.Fatalf("untrusted command not failed durably: %+v", ack)
		}
	}
}

// verifyMonotonicAcks checks that acknowledgements for id never fall below
// floor or below an earlier acknowledgement.
func verifyMonotonicAcks(t *testing.T, records []testutil.AckRecord, id string, floor float64) {
	t.Helper()
	for _, record := range records {
		if record.CommandID != id {
			continue
		}
		if record.Ack.Pct < floor {
			t.Fatalf("ack for %q regressed to %v", id, record.Ack.Pct)
		}
		floor = record.Ack.Pct
	}
}

// journaledAck is the acknowledgement expected for a redelivered command.
type journaledAck struct {
	status string
	pct    float64
}

func verifyJournaledAcks(t *testing.T, records []testutil.AckRecord) {
	t.Helper()
	want := map[string]journaledAck{
		"done":    {status: "succeeded", pct: 100},
		"started": {status: "failed", pct: 100},
	}
	seen := map[string]int{}
	for _, record := range records {
		if err := checkJournaledAck(record, want); err != nil {
			t.Fatal(err)
		}
		seen[record.CommandID]++
	}
	if len(seen) != len(want) || seen["done"] != 1 || seen["started"] != 1 {
		t.Fatalf("unexpected acks %v", seen)
	}
}

// checkJournaledAck compares one received ack with the journaled expectation.
func checkJournaledAck(record testutil.AckRecord, want map[string]journaledAck) error {
	expected, ok := want[record.CommandID]
	ack := record.Ack
	if !ok || ack.Status != expected.status || ack.Pct != expected.pct {
		return fmt.Errorf("redelivery ignored the journal for %q: status=%q pct=%v", record.CommandID, ack.Status, ack.Pct)
	}
	if ack.Status == "running" && ack.Phase != "testing" {
		return fmt.Errorf("redelivered %q progress lost its journaled phase", record.CommandID)
	}
	return nil
}

func TestAC4ResumeWhileHeldClearsPauseAfterRepair(t *testing.T) {
	cfg := bootstrap(t)
	binary := os.Getenv("SPEEDTEST_OOKLA_BINARY")
	t.Setenv("SPEEDTEST_OOKLA_BINARY", filepath.Join(t.TempDir(), "missing"))
	center := testutil.NewCenter(testutil.WithCommands(testutil.Command{ID: "resume", Type: "resume"}))
	defer center.Close()
	loop, err := New(cfg, parseURL(t, center.URL), "test-node-credential", "test", quietLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loop.Close() }()
	loop.Scheduler.Pause()
	loop.Controller.Once(t.Context())
	acks := center.Acks()
	if len(acks) != 1 || acks[0].Ack.Status != "failed" || !mentions(acks[0].Ack.Error, "engine") {
		t.Fatal("held resume was not refused with a remedy")
	}
	if loop.Scheduler.Schedule().Enabled || len(center.Results()) > 0 {
		t.Fatal("held resume enabled measurements")
	}
	t.Setenv("SPEEDTEST_OOKLA_BINARY", binary)
	loop.Controller.Once(t.Context())
	verifyCenterTimer(t, loop)
}
