package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/agent/testutil"
)

func nativeVersionFixture(t *testing.T) (runner *Ookla, binary, calls string) {
	t.Helper()
	binary = testutil.BuildFakeSpeedtest(t)
	calls = filepath.Join(t.TempDir(), "calls")
	t.Setenv("SPEEDTEST_FAKE_VERSION_CALLS", calls)
	t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", observedBanner)
	runner = newEngine(t, Config{Binary: binary, Args: []string{}})
	runner.ver.hold = time.Second
	return runner, binary, calls
}

func nativeDiagnostic(ctx context.Context, runner *Ookla) (Result, Diagnostic) {
	result, err := runner.Run(ctx, Options{})
	return result, Diagnose(ctx, result, err)
}

func fixtureCalls(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

func countCalls(calls []string, want string) int {
	count := 0
	for _, call := range calls {
		if call == want {
			count++
		}
	}
	return count
}

func TestOoklaVersionFallbackForMeasurementWithoutVersion(t *testing.T) {
	runner, _, calls := nativeVersionFixture(t)
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:1")
	t.Setenv("SPEEDTEST_FAKE_VERSION_STDERR", "private-fixture-sentinel")
	result, diag := nativeDiagnostic(t.Context(), runner)
	if diag.Stage != "complete" || diag.CLIVersion != "1.2.0.84" || !diag.VersionFromExecutable {
		t.Fatalf("diagnostic = %+v, want verified local version", diag)
	}
	if strings.Contains(string(result.Raw), "1.2.0.84") || strings.Contains(string(result.Raw), "private-fixture-sentinel") {
		t.Fatal("local probe modified the measurement payload")
	}
	if calls := fixtureCalls(t, calls); len(calls) != 2 || countCalls(calls, "--version") != 1 {
		t.Fatalf("calls = %v, want one measurement and one probe", calls)
	}
	result.Raw = []byte(`{"cliVersion":"2.0"}`)
	if reported := Diagnose(t.Context(), result, nil); reported.CLIVersion != "2.0" || reported.VersionFromExecutable {
		t.Fatalf("diagnostic = %+v, want reported version", reported)
	}
}

func TestAC3OoklaSharesVersionProbeAcrossConcurrentLookups(t *testing.T) {
	runner, binary, calls := nativeVersionFixture(t)
	release := filepath.Join(t.TempDir(), "version-release")
	t.Setenv("SPEEDTEST_FAKE_VERSION_RELEASE_FILE", release)
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	identity, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	probes := concurrentVersionLookups(runner.ver, file, identity)
	shared := assertSameVersionFlight(t, probes)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	assertSharedVersionCompleted(t, runner, file, identity, probes, shared, calls)
}

func concurrentVersionLookups(state *versionState, file *os.File, identity os.FileInfo) [5]versionProbe {
	var probes [5]versionProbe
	var runs sync.WaitGroup
	for i := range probes {
		index := i
		runs.Go(func() { probes[index] = state.lookup(file, identity) })
	}
	runs.Wait()
	return probes
}

func assertSameVersionFlight(t *testing.T, probes [5]versionProbe) *versionFlight {
	t.Helper()
	shared := probes[0].flight
	if shared == nil {
		t.Fatal("first lookup did not start a version probe")
	}
	for i, probe := range probes {
		if probe.flight != shared {
			t.Fatalf("lookup %d did not share the in-flight probe", i)
		}
	}
	return shared
}

func assertSharedVersionCompleted(t *testing.T, runner *Ookla, file *os.File, identity os.FileInfo, probes [5]versionProbe, shared *versionFlight, calls string) {
	t.Helper()
	deadline := time.NewTimer(defaultVersionProbeTimeout + time.Second)
	defer deadline.Stop()
	select {
	case <-shared.done:
	case <-deadline.C:
		t.Fatal("shared version probe did not finish within its bounded timeout")
	}
	for i, probe := range probes {
		if got := probe.wait(t.Context()); got != "1.2.0.84" {
			t.Fatalf("lookup %d version = %q", i, got)
		}
	}
	if cached := runner.ver.lookup(file, identity); cached.flight != nil || cached.version != "1.2.0.84" {
		t.Fatalf("version cache = %+v, want verified version", cached)
	}
	lines := fixtureCalls(t, calls)
	if countCalls(lines, "--version") != 1 || countCalls(lines, "--measure") != 0 {
		t.Fatalf("calls = %v, want one shared local probe and no measurement", lines)
	}
}

func TestAC1AC2OoklaReprobesReplacedExecutable(t *testing.T) {
	runner, binary, calls := nativeVersionFixture(t)
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:1")
	if _, diag := nativeDiagnostic(t.Context(), runner); diag.CLIVersion != "1.2.0.84" {
		t.Fatalf("original version = %q", diag.CLIVersion)
	}
	if err := os.Rename(testutil.BuildFakeSpeedtest(t), binary); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 2.2.0.84 (ea6b6773cf)")
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:2")
	t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "1500ms")
	result, err := runner.Run(t.Context(), Options{})
	if result.versionProbe.flight == nil {
		t.Fatal("replacement executable did not start a version probe")
	}
	deadline := time.NewTimer(defaultVersionProbeTimeout + time.Second)
	defer deadline.Stop()
	select {
	case <-result.versionProbe.flight.done:
	case <-deadline.C:
		t.Fatal("replacement version probe did not finish within its bounded timeout")
	}
	if diag := Diagnose(t.Context(), result, err); diag.CLIVersion != "2.2.0.84" {
		t.Fatalf("replacement version = %q", diag.CLIVersion)
	}
	lines := fixtureCalls(t, calls)
	if got := countCalls(lines, "--version"); got != 2 {
		t.Fatalf("version probe count = %d, want two", got)
	}
	if got := countCalls(lines, "--measure"); got != 2 {
		t.Fatalf("measurement count = %d, want two", got)
	}
}

func TestOoklaReprobesSameInodeWithRestoredMtime(t *testing.T) {
	runner, binary, calls := nativeVersionFixture(t)
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:1")
	if _, diag := nativeDiagnostic(t.Context(), runner); diag.CLIVersion != "1.2.0.84" {
		t.Fatalf("original version = %q", diag.CLIVersion)
	}
	overwriteExecutablePreservingMtime(t, binary)
	t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", "Speedtest by Ookla 2.2.0.84 (ea6b6773cf)")
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "finish:2")
	if _, diag := nativeDiagnostic(t.Context(), runner); diag.CLIVersion != "2.2.0.84" {
		t.Fatalf("rewritten version = %q", diag.CLIVersion)
	}
	if got := countCalls(fixtureCalls(t, calls), "--version"); got != 2 {
		t.Fatalf("version probe count = %d, want two", got)
	}
}

func overwriteExecutablePreservingMtime(t *testing.T, path string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Writing back the same executable bytes changes ctime without risking a corrupt ELF.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("fixture did not preserve inode, size and mtime")
	}
}

func TestOoklaUnavailableVersionDoesNotChangeMeasurement(t *testing.T) {
	for _, tc := range []struct{ name, banner, delay string }{
		{"timeout", observedBanner, "3s"},
		{"malformed", "malformed-private-fixture-sentinel", ""},
		{"oversized", observedBanner + strings.Repeat("a", maxVersionOutput), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, _, calls := nativeVersionFixture(t)
			t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:1")
			runner.ver.timeout = 250 * time.Millisecond
			t.Setenv("SPEEDTEST_FAKE_VERSION_BANNER", tc.banner)
			t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", tc.delay)
			for range 2 {
				result, diag := nativeDiagnostic(t.Context(), runner)
				if diag.Stage != "complete" || diag.CLIVersion != diagUnknown || strings.Contains(string(result.Raw), "private-fixture-sentinel") {
					t.Fatalf("unexpected measurement or diagnostic: %+v, %+v", result, diag)
				}
			}
			if lines := fixtureCalls(t, calls); countCalls(lines, "--version") != 1 || countCalls(lines, "--measure") != 2 {
				t.Fatalf("calls = %v, want one probe and two measurements", lines)
			}
		})
	}
}

func TestOoklaKeepsConfiguredWrapperInvocation(t *testing.T) {
	_, native, calls := nativeVersionFixture(t)
	argv0 := filepath.Join(t.TempDir(), "argv0")
	t.Setenv("SPEEDTEST_TEST_NATIVE", native)
	t.Setenv("SPEEDTEST_TEST_ARGV0", argv0)
	wrapper := script(t, `printf '%s' "$0" > "$SPEEDTEST_TEST_ARGV0"
exec "$SPEEDTEST_TEST_NATIVE" "$@"
`)
	alias := filepath.Join(t.TempDir(), "speedtest")
	if err := os.Symlink(wrapper, alias); err != nil {
		t.Fatal(err)
	}
	runner := newEngine(t, Config{Binary: alias, Args: []string{}})
	if _, diag := nativeDiagnostic(t.Context(), runner); diag.Stage != "complete" || diag.CLIVersion != diagUnknown {
		t.Fatalf("wrapper diagnostic = %+v", diag)
	}
	got, err := os.ReadFile(argv0)
	if err != nil || string(got) != alias {
		t.Fatalf("wrapper argv0 = %q, want %q, error = %v", got, alias, err)
	}
	if lines := fixtureCalls(t, calls); len(lines) != 1 || lines[0] != "--measure" {
		t.Fatalf("calls = %v, want a single unchanged wrapper measurement", lines)
	}
}

func TestCloseProbesJoinsPendingVersionCommand(t *testing.T) {
	runner, _, calls := nativeVersionFixture(t)
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:1")
	t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "3s")
	_, _ = runner.Run(t.Context(), Options{})
	runner.ver.mu.Lock()
	pending := len(runner.ver.active)
	runner.ver.mu.Unlock()
	if pending != 1 {
		t.Fatalf("pending version probes = %d, want 1", pending)
	}
	if countCalls(fixtureCalls(t, calls), "--version") != 1 {
		t.Fatal("delayed version subprocess did not start")
	}
	started := time.Now()
	runner.CloseProbes()
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("probe shutdown took %s, want under 1s", elapsed)
	}
	runner.CloseProbes() // repeated shutdown is safe
	runner.ver.mu.Lock()
	remaining, closed := len(runner.ver.active), runner.ver.closed
	runner.ver.mu.Unlock()
	if remaining != 0 || !closed {
		t.Fatalf("probe shutdown incomplete: remaining=%d closed=%t", remaining, closed)
	}
}

// Replacing the binary must not hide an older in-flight probe from shutdown.
func TestCloseProbesJoinsBothReplacedExecutableFlights(t *testing.T) {
	runner, binary, calls := nativeVersionFixture(t)
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:1")
	runner.ver.hold = 10 * time.Millisecond
	runner.ver.timeout = 15 * time.Second
	t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "10s")
	defer runner.CloseProbes()

	runVersionProbeMeasurement(t, runner)
	if err := os.Rename(testutil.BuildFakeSpeedtest(t), binary); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "start:2")
	runVersionProbeMeasurement(t, runner)
	flights := awaitBothVersionFlights(t, runner, calls)
	if sameFileState(flights[0].identity, flights[1].identity) {
		t.Fatal("replacement did not create distinct executable identities")
	}
	assertBothVersionFlightsClosed(t, runner, flights)
}

func runVersionProbeMeasurement(t *testing.T, runner *Ookla) {
	t.Helper()
	if _, err := runner.Run(t.Context(), Options{}); err != nil {
		t.Fatal(err)
	}
}

func awaitBothVersionFlights(t *testing.T, runner *Ookla, calls string) []*versionFlight {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var flights []*versionFlight
	for {
		runner.ver.mu.Lock()
		flights = flights[:0]
		for flight := range runner.ver.active {
			flights = append(flights, flight)
		}
		latest := runner.ver.flight
		runner.ver.mu.Unlock()
		versionCalls := countCalls(fixtureCalls(t, calls), "--version")
		if len(flights) == 2 && versionCalls == 2 {
			if latest != flights[0] && latest != flights[1] {
				t.Fatal("latest flight does not belong to the two active probes")
			}
			return flights
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending version probes = %d, version calls = %d; want two of each", len(flights), versionCalls)
		}
		time.Sleep(time.Millisecond)
	}
}

func assertBothVersionFlightsClosed(t *testing.T, runner *Ookla, flights []*versionFlight) {
	t.Helper()
	started := time.Now()
	runner.CloseProbes()
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("two-probe shutdown took %s, want under 1s", elapsed)
	}
	runner.CloseProbes()
	for _, flight := range flights {
		select {
		case <-flight.done:
		default:
			t.Fatal("replaced executable probe was not joined")
		}
	}
	runner.ver.mu.Lock()
	remaining, closed := len(runner.ver.active), runner.ver.closed
	cachedVersion, cachedFile, latest := runner.ver.version, runner.ver.file, runner.ver.flight
	runner.ver.mu.Unlock()
	if remaining != 0 || !closed || cachedVersion != "" || cachedFile != nil || latest != nil {
		t.Fatalf("probe shutdown retained state: remaining=%d closed=%t cachedVersion=%q cachedFile=%t latest=%t", remaining, closed, cachedVersion, cachedFile != nil, latest != nil)
	}
}

func TestPinnedFailureLeavesRetryBudgetWhenVersionProbeIsPending(t *testing.T) {
	runner, _, _ := nativeVersionFixture(t)
	t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "3s")
	runner.ver.hold, runner.ver.timeout = 2*time.Second, 2*time.Second
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := runner.Run(ctx, Options{ServerID: 54321})
	var runErr *RunError
	if !errors.As(err, &runErr) || runErr.Class != ServerUnavailable {
		t.Fatalf("pinned failure = %v, want server_unavailable", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("version probe consumed the retry budget: %v", ctx.Err())
	}
}

func TestObservedExecutableRejectsRestoredAlias(t *testing.T) {
	_, a, _ := nativeVersionFixture(t)
	release := holdFixtureProcess(t)
	b := testutil.BuildFakeSpeedtest(t)
	alias := filepath.Join(t.TempDir(), "speedtest")
	replaceFixtureAlias(t, alias, a)
	cmd := exec.CommandContext(t.Context(), alias)
	expected := configuredExecutable(t.Context(), cmd)
	replaceFixtureAlias(t, alias, b)
	startFixtureProcess(t, cmd)
	replaceFixtureAlias(t, alias, a)
	if observed := observedExecutable(cmd.Process.Pid, expected); observed != nil {
		_ = observed.Close()
		t.Fatal("attributed B's measurement to configured executable A")
	}
	release()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestObservedExecutableRejectsRestoredDirectory(t *testing.T) {
	_, a, _ := nativeVersionFixture(t)
	release := holdFixtureProcess(t)
	b := testutil.BuildFakeSpeedtest(t)
	root := t.TempDir()
	live, standby, saved := filepath.Join(root, "live"), filepath.Join(root, "standby"), filepath.Join(root, "saved")
	moveFixturePath(t, filepath.Dir(a), live)
	moveFixturePath(t, filepath.Dir(b), standby)
	cmd := exec.CommandContext(t.Context(), filepath.Join(live, filepath.Base(a)))
	expected := configuredExecutable(t.Context(), cmd)
	moveFixturePath(t, live, saved)
	moveFixturePath(t, standby, live)
	startFixtureProcess(t, cmd)
	moveFixturePath(t, live, standby)
	moveFixturePath(t, saved, live)
	if observed := observedExecutable(cmd.Process.Pid, expected); observed != nil {
		_ = observed.Close()
		t.Fatal("attributed B's measurement to configured executable A after its directory was restored")
	}
	release()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestProbeUsesObservedFileAfterAliasReplacement(t *testing.T) {
	runner, a, calls := nativeVersionFixture(t)
	release := holdFixtureProcess(t)
	b, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "speedtest")
	replaceFixtureAlias(t, alias, a)
	cmd := exec.CommandContext(t.Context(), alias)
	expected := configuredExecutable(t.Context(), cmd)
	startFixtureProcess(t, cmd)
	observed := observedExecutable(cmd.Process.Pid, expected)
	if observed == nil {
		t.Fatal("could not observe the started executable")
	}
	defer func() { _ = observed.Close() }()
	replaceFixtureAlias(t, alias, b)
	if got := runner.ver.lookup(observed, expected).wait(t.Context()); got != "1.2.0.84" {
		t.Fatalf("actual executable's version = %q, want 1.2.0.84", got)
	}
	release()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if lines := fixtureCalls(t, calls); countCalls(lines, "--version") != 1 || countCalls(lines, "--measure") != 1 {
		t.Fatalf("calls = %v, want one measurement and one probe", lines)
	}
}

func TestObservedExecutableMayExitBeforeInspection(t *testing.T) {
	_, binary, _ := nativeVersionFixture(t)
	cmd := exec.CommandContext(t.Context(), binary, "--version")
	expected := configuredExecutable(t.Context(), cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if file := observedExecutable(cmd.Process.Pid, expected); file != nil {
		_ = file.Close()
		t.Fatal("accepted a process that had already exited and been reaped")
	}
}

func holdFixtureProcess(t *testing.T) func() {
	t.Helper()
	releasePath := filepath.Join(t.TempDir(), "release")
	t.Setenv("SPEEDTEST_FAKE_MEASURE_WAIT_FOR_VERSION", "release:"+releasePath)
	return func() {
		if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func startFixtureProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
}

func replaceFixtureAlias(t *testing.T, alias, target string) {
	t.Helper()
	if err := os.Symlink(target, alias+".next"); err != nil {
		t.Fatal(err)
	}
	moveFixturePath(t, alias+".next", alias)
}

func moveFixturePath(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}
