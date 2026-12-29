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
)

const observedBanner = "Speedtest by Ookla 1.2.0.84 (ea6b6773cf) Linux/x86_64-linux-musl"

// toolTemplate is an offline fixture: it logs its argv, answers --version, and
// otherwise prints measurement JSON.
const toolTemplate = `#!/bin/sh
echo "$*" >> 'COUNTER'
if [ "$1" = "--version" ]; then
BODY
exit 0
fi
echo '{"type":"result","timestamp":"2026-01-01T00:00:00Z","ping":{"latency":1},"download":{"bandwidth":1},"upload":{"bandwidth":1},"server":{"id":1}}'
`

func installTool(t *testing.T, path, counter, body string) {
	t.Helper()
	script := strings.NewReplacer("COUNTER", counter, "BODY", body).Replace(toolTemplate)
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func newTool(t *testing.T, body string) (e *Ookla, bin, counter string) {
	t.Helper()
	dir := t.TempDir()
	bin, counter = filepath.Join(dir, "speedtest"), filepath.Join(dir, "calls")
	installTool(t, bin, counter, body)
	e, err := NewOokla(Config{Binary: bin, Args: []string{"--measure"}, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return e, bin, counter
}

func runDiag(e *Ookla) (Result, Diagnostic) {
	res, err := e.Run(context.Background(), Options{})
	return res, Diagnose(context.Background(), res, err)
}

func callLog(t *testing.T, counter string) []string {
	t.Helper()
	data, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func countCalls(lines []string, want string) int {
	n := 0
	for _, l := range lines {
		if l == want {
			n++
		}
	}
	return n
}

func TestOoklaVersionFallbackForMeasurementWithoutVersion(t *testing.T) {
	e, _, counter := newTool(t, "echo '"+observedBanner+"'")
	e.ver.hold = 5 * time.Second // generous only so a loaded host still sees the banner
	res, d := runDiag(e)
	if d.Stage != "complete" || d.ExitFamily != "ok" {
		t.Fatalf("measurement did not succeed: %+v", d)
	}
	if d.CLIVersion != "1.2.0.84" {
		t.Fatalf("CLIVersion = %q, want 1.2.0.84", d.CLIVersion)
	}
	if strings.Contains(string(res.Raw), "1.2.0.84") {
		t.Fatalf("version must not be copied into Raw")
	}
	lines := callLog(t, counter)
	if countCalls(lines, "--version") != 1 || countCalls(lines, "--measure") != 1 || len(lines) != 2 {
		t.Fatalf("unexpected calls: %q", lines)
	}
}

func TestOoklaProbesOncePerExecutable(t *testing.T) {
	e, _, counter := newTool(t, "echo '"+observedBanner+"'")
	e.ver.hold = 5 * time.Second
	for i := 0; i < 3; i++ {
		if _, d := runDiag(e); d.CLIVersion != "1.2.0.84" {
			t.Fatalf("run %d CLIVersion = %q", i, d.CLIVersion)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, d := runDiag(e); d.CLIVersion != "1.2.0.84" {
				t.Errorf("concurrent CLIVersion = %q", d.CLIVersion)
			}
		}()
	}
	wg.Wait()
	lines := callLog(t, counter)
	if got := countCalls(lines, "--version"); got != 1 {
		t.Fatalf("--version probes = %d, want 1", got)
	}
	if got := countCalls(lines, "--measure"); got != 11 {
		t.Fatalf("measurements = %d, want 11", got)
	}
	if len(lines) != 12 {
		t.Fatalf("unexpected extra calls: %q", lines)
	}
}

func TestOoklaReprobesReplacedExecutable(t *testing.T) {
	e, bin, counter := newTool(t, "echo '"+observedBanner+"'")
	e.ver.hold = 5 * time.Second
	firstResult, firstDiagnostic := runDiag(e)
	if firstDiagnostic.CLIVersion != "1.2.0.84" {
		t.Fatalf("first CLIVersion = %q", firstDiagnostic.CLIVersion)
	}
	installTool(t, bin, counter, "echo 'Speedtest by Ookla 1.3.0.1 (abc123) Linux/x86_64'")
	if stale := Diagnose(t.Context(), firstResult, nil); stale.CLIVersion != diagUnknown {
		t.Fatalf("stale executable CLIVersion = %q, want unknown", stale.CLIVersion)
	}
	if _, d := runDiag(e); d.CLIVersion != "1.3.0.1" {
		t.Fatalf("after replacement CLIVersion = %q, want 1.3.0.1", d.CLIVersion)
	}
	if got := countCalls(callLog(t, counter), "--version"); got != 2 {
		t.Fatalf("--version probes = %d, want 2", got)
	}
	installTool(t, bin, counter, "echo 'OtherTool 9.9.9'")
	if _, d := runDiag(e); d.CLIVersion != diagUnknown {
		t.Fatalf("non-Ookla replacement CLIVersion = %q, want unknown", d.CLIVersion)
	}
}

func TestOoklaVersionProbeTimeoutKeepsMeasurement(t *testing.T) {
	e, _, counter := newTool(t, "sleep 2")
	e.ver.timeout = 50 * time.Millisecond // per instance: no global to race with the async probe
	start := time.Now()
	_, d := runDiag(e)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("run took %v with a hung probe", elapsed)
	}
	if d.CLIVersion != diagUnknown {
		t.Fatalf("CLIVersion = %q, want unknown", d.CLIVersion)
	}
	lines := callLog(t, counter)
	if countCalls(lines, "--measure") != 1 {
		t.Fatalf("measurement did not run: %q", lines)
	}
	runDiag(e)
	if got := countCalls(callLog(t, counter), "--version"); got != 1 {
		t.Fatalf("definitive probe failure was re-spawned: %d probes", got)
	}
}

func TestOoklaVersionDoesNotLeakHostText(t *testing.T) {
	e, _, _ := newTool(t, "echo 'Speedtest by Ookla 1.2.0.84 (ea6b6773cf) Linux/SECRET-HOST'; echo SECRET-HOST >&2")
	e.ver.hold = 5 * time.Second
	res, d := runDiag(e)
	if d.CLIVersion != "1.2.0.84" {
		t.Fatalf("CLIVersion = %q, want 1.2.0.84", d.CLIVersion)
	}
	for _, s := range []string{res.Error, d.Stage, d.ExitFamily, d.CLIVersion, string(res.Raw)} {
		if strings.Contains(s, "SECRET") {
			t.Fatalf("leaked host text: %q", s)
		}
	}
}

func TestParseVersionBanner(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"observed", observedBanner + "\n", "1.2.0.84"},
		{"no newline", observedBanner, "1.2.0.84"},
		{"other tool", "OtherTool 1.2.0.84 (abc)", ""},
		{"empty", "", ""},
		{"no build", "Speedtest by Ookla 1.2.0.84", ""},
		{"unclosed build", "Speedtest by Ookla 1.2.0.84 (abc", ""},
		{"non-hex build", "Speedtest by Ookla 1.2.0.84 (xyz)", ""},
		{"non-numeric", "Speedtest by Ookla 1.x.0.1 (abc)", ""},
		{"three components", "Speedtest by Ookla 1.2.0 (abc)", ""},
		{"banner on second line", "noise\n" + observedBanner, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseVersionBanner([]byte(c.in)); got != c.want {
				t.Errorf("parseVersionBanner(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestDiagnosePrefersReportedVersion(t *testing.T) {
	e, _, _ := newTool(t, "echo '"+observedBanner+"'")
	e.ver.hold = 5 * time.Second
	res, err := e.Run(t.Context(), Options{})
	res.Raw = []byte(`{"cliVersion":"2.0"}`)
	if got := Diagnose(t.Context(), res, err); got.CLIVersion != "2.0" || got.VersionFromExecutable {
		t.Fatalf("diagnostic = %+v, want the reported 2.0", got)
	}
}

func TestZeroValueOoklaHasNoVersion(t *testing.T) {
	ctx := context.Background()
	if got := (&Ookla{}).startVersionProbe(ctx, &exec.Cmd{}).wait(ctx); got.value != "" {
		t.Fatalf("zero-value engine returned version %q", got.value)
	}
}

func TestAC2SharedVersionProbeSurvivesInitialCancellation(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	t.Setenv("SPEEDTEST_TEST_VERSION_RELEASE", release)
	probeBody := "while [ ! -e \"$SPEEDTEST_TEST_VERSION_RELEASE\" ]; do sleep 0.01; done\n" +
		"echo '" + observedBanner + "'"
	e, binary, calls := newTool(t, probeBody)
	e.ver.timeout = 4 * time.Second
	e.ver.hold = 4 * time.Second
	firstContext, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()

	first := e.startVersionProbe(firstContext, exec.CommandContext(firstContext, binary))
	second := e.startVersionProbe(t.Context(), exec.CommandContext(t.Context(), binary))
	if first.flight == nil || first.flight != second.flight {
		t.Fatal("callers did not share the same running probe")
	}
	deadline := time.Now().Add(2 * time.Second)
	for countCalls(callLog(t, calls), "--version") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("version process did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelFirst()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := second.wait(t.Context()).verifiedValue(); got != "1.2.0.84" {
		t.Fatalf("live caller got version %q after the other caller canceled", got)
	}
	if got := first.wait(firstContext).verifiedValue(); got != "" {
		t.Fatalf("canceled caller got version %q", got)
	}
	if got := countCalls(callLog(t, calls), "--version"); got != 1 {
		t.Fatalf("shared process started %d times, want one", got)
	}
}

func TestOoklaUsesOneResolvedExecutableAcrossAliasReplacement(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	aCalls, bCalls := filepath.Join(dir, "a.calls"), filepath.Join(dir, "b.calls")
	installTool(t, a, aCalls, "echo '"+observedBanner+"'")
	installTool(t, b, bCalls, "echo 'Speedtest by Ookla 2.2.0.84 (abc123)'")
	alias := filepath.Join(dir, "speedtest")
	setExecutableAlias(t, alias, a)
	runner := newEngine(t, Config{Binary: alias, Args: []string{"--measure"}})
	runner.ver.hold = 5 * time.Second

	cmd := exec.CommandContext(t.Context(), alias, "--measure")
	probe := runner.startVersionProbe(t.Context(), cmd)
	setExecutableAlias(t, alias, b)
	result, err := runOoklaMeasurement(t.Context(), cmd)
	result.versionProbe = probe
	if diag := Diagnose(t.Context(), result, err); diag.Stage != "complete" || diag.CLIVersion != "1.2.0.84" {
		t.Fatalf("prepared run diagnostic = %+v, want A", diag)
	}
	setExecutableAlias(t, alias, a)
	if _, diag := runDiag(runner); diag.CLIVersion != "1.2.0.84" {
		t.Fatalf("restored alias diagnostic = %+v, want A", diag)
	}
	if len(callLog(t, bCalls)) != 0 || countCalls(callLog(t, aCalls), "--version") != 1 {
		t.Fatal("retargeting the alias changed an already prepared command or its cached probe")
	}

	setExecutableAlias(t, alias, b)
	if _, diag := runDiag(runner); diag.CLIVersion != "2.2.0.84" {
		t.Fatalf("next run diagnostic = %+v, want B", diag)
	}
	if calls := callLog(t, bCalls); len(calls) != 2 || countCalls(calls, "--version") != 1 {
		t.Fatalf("replacement executable calls = %v, want one probe and one measurement", calls)
	}
}

func setExecutableAlias(t *testing.T, alias, target string) {
	t.Helper()
	staged := alias + ".next"
	if err := os.Symlink(target, staged); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, alias); err != nil {
		t.Fatal(err)
	}
}

func TestOoklaReprobesSameInodeWithRestoredMtime(t *testing.T) {
	e, bin, counter := newTool(t, "echo '"+observedBanner+"'")
	e.ver.hold = 5 * time.Second
	if _, d := runDiag(e); d.CLIVersion != "1.2.0.84" {
		t.Fatalf("first version = %q", d.CLIVersion)
	}
	overwriteVersionPreservingMtime(t, bin)
	if _, d := runDiag(e); d.CLIVersion != "1.3.0.84" {
		t.Fatalf("version after overwrite = %q, want 1.3.0.84", d.CLIVersion)
	}
	lines := callLog(t, counter)
	if len(lines) != 4 || countCalls(lines, "--version") != 2 || countCalls(lines, "--measure") != 2 {
		t.Fatalf("expected one probe and one measurement per executable state, got %q", lines)
	}
}

func overwriteVersionPreservingMtime(t *testing.T, bin string) {
	t.Helper()
	before, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(script), "1.2.0.84", "1.3.0.84", 1)
	if err := os.WriteFile(bin, []byte(changed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(bin, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("fixture did not preserve inode, size and mtime")
	}
}

func TestPinnedFailureLeavesRetryBudgetWhenVersionProbeIsPending(t *testing.T) {
	binary := script(t, `if [ "$1" = --version ]; then
	exec sleep 3
fi
printf '%s\n' 'Server unavailable' >&2
exit 1
`)
	runner := newEngine(t, Config{Binary: binary, Args: []string{}})
	runner.ver.hold = 2 * time.Second
	runner.ver.timeout = 2 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := runner.Run(ctx, Options{ServerID: 42})
	var runErr *RunError
	if !errors.As(err, &runErr) || runErr.Class != ServerUnavailable {
		t.Fatalf("pinned failure = %v, want server_unavailable", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("version probe consumed the retry budget: %v", ctx.Err())
	}
}
