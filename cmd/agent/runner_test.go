package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/agent/report"

	"github.com/jooservices/speedtest/internal/agent/testutil"
)

func TestRunAgentInvalidEngineEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPEEDTEST_SPOOL_DIR", filepath.Join(dir, "spool"))
	writeConfig(t, filepath.Join(dir, "config.yaml"), "name: node\n")
	writeCredential(t, filepath.Join(dir, "credential"), "secret", 0600)
	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", filepath.Join(dir, "credential"))
	t.Setenv("SPEEDTEST_AGENT_CENTER", "http://center.invalid")
	t.Setenv("SPEEDTEST_OOKLA_ARGS", "invalid-json")
	var out, errout bytes.Buffer
	if code := run(context.Background(), []string{"run"}, &out, &errout); code != 1 || !strings.Contains(out.String(), "agent initialization failed") {
		t.Fatalf("code=%d log=%s", code, out.String())
	}
}

func TestRunAgentControlAndEngine(t *testing.T) {
	center := testutil.NewCenter(testutil.WithCommands(testutil.Command{ID: "manual", Type: "run_now"}))
	defer center.Close()
	dir := t.TempDir()
	t.Setenv("SPEEDTEST_SPOOL_DIR", filepath.Join(dir, "spool"))
	writeConfig(t, filepath.Join(dir, "config.yaml"), "name: node\n")
	writeCredential(t, filepath.Join(dir, "credential"), "test-node-credential", 0600)
	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", filepath.Join(dir, "credential"))
	t.Setenv("SPEEDTEST_AGENT_CENTER", center.URL)
	t.Setenv("SPEEDTEST_OOKLA_BINARY", testutil.BuildFakeSpeedtest(t))
	t.Setenv("SPEEDTEST_OOKLA_ARGS", `["--scenario","success"]`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errout safeLog
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"run"}, &out, &errout) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "speed test finished") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("code=%d log=%s", code, out.String())
	}
	if len(center.Heartbeats()) != 1 || len(center.Acks()) != 1 || center.Acks()[0].Ack.Status != "running" {
		t.Fatal("control protocol did not complete")
	}
	if !strings.Contains(out.String(), "speed test finished") || strings.Contains(out.String(), "speed test failed") || strings.Contains(out.String(), "test-node-credential") {
		t.Fatalf("agent log=%s", out.String())
	}
}

type safeLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *safeLog) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *safeLog) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func TestAgentRunFailureExitCodes(t *testing.T) {
	t.Setenv("SPEEDTEST_AGENT_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", filepath.Join(t.TempDir(), "credential"))
	var out, errout bytes.Buffer
	if code := run(t.Context(), []string{"run", "--unknown"}, &out, &errout); code != 2 {
		t.Fatal(code)
	}
	dir := t.TempDir()
	writeCredential(t, filepath.Join(dir, "credential"), "secret", 0600)
	t.Setenv("SPEEDTEST_AGENT_CREDENTIAL", filepath.Join(dir, "credential"))
	t.Setenv("SPEEDTEST_AGENT_CENTER", "http://127.0.0.1:1")
	spool := filepath.Join(dir, "spool")
	t.Setenv("SPEEDTEST_SPOOL_DIR", spool)
	// A corrupt private spool is a startup failure, never an apparently healthy agent.
	if err := os.Mkdir(spool, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, "spool.sqlite"), []byte("invalid database"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run(t.Context(), []string{"run"}, &out, &errout); code != 1 {
		t.Fatal(code)
	}
	if strings.Contains(out.String(), "secret") {
		t.Fatal("credential leaked")
	}
}

func TestAgentSignalHelper(t *testing.T) {
	if os.Getenv("SPEEDTEST_SIGNAL_HELPER") != "1" {
		return
	}
	os.Args = []string{"agent", "run"}
	main()
}

func TestAgentSignalsJoinAndCloseSpool(t *testing.T) {
	t.Run("AC1 AC2 wait for engine entry and retain the interrupted result", func(t *testing.T) {
		t.Setenv("SPEEDTEST_SPOOL_MAX_BYTES", "")
		checkAgentSignals(t)
	})
	t.Run("AC3 child ignores a hostile one-byte parent spool limit", func(t *testing.T) {
		// Set only in the parent to prove the child's allowlisted environment isolates it; never forwarded.
		t.Setenv("SPEEDTEST_SPOOL_MAX_BYTES", "1")
		checkAgentSignals(t)
	})
	t.Run("AC4 delayed version probe is joined before agent exit", func(t *testing.T) {
		t.Setenv("SPEEDTEST_SPOOL_MAX_BYTES", "")
		t.Setenv("SPEEDTEST_FAKE_VERSION_DELAY", "500ms")
		checkAgentSignals(t)
	})
}

func checkAgentSignals(t *testing.T) {
	t.Helper()
	for _, sig := range []os.Signal{syscall.SIGTERM, os.Interrupt} {
		t.Run(sig.String(), func(t *testing.T) {
			timeline := newSignalTimeline()
			defer timeline.report(t)
			center := testutil.NewCenter(testutil.WithCommands(testutil.Command{ID: "manual-signal", Type: "run_now"}))
			defer center.Close()
			dir := t.TempDir()
			writeConfig(t, filepath.Join(dir, "config.yaml"), "name: node\n")
			writeCredential(t, filepath.Join(dir, "credential"), "test-node-credential", 0600)
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary, "-test.run=^TestAgentSignalHelper$")
			ready := filepath.Join(dir, "engine-ready")
			// Use only fixture settings, including a working directory without .env.
			cmd.Dir = dir
			cmd.Env = []string{
				"GOMAXPROCS=" + os.Getenv("GOMAXPROCS"),
				"SPEEDTEST_SIGNAL_HELPER=1",
				"SPEEDTEST_AGENT_CONFIG=" + filepath.Join(dir, "config.yaml"),
				"SPEEDTEST_AGENT_CREDENTIAL=" + filepath.Join(dir, "credential"),
				"SPEEDTEST_AGENT_CENTER=" + center.URL,
				"SPEEDTEST_SPOOL_DIR=" + filepath.Join(dir, "spool"),
				"SPEEDTEST_AGENT_UPDATE_DIR=" + filepath.Join(dir, "update"),
				"SPEEDTEST_AGENT_INBOX_DIR=" + filepath.Join(dir, "inbox"),
				"SPEEDTEST_OOKLA_BINARY=" + testutil.BuildFakeSpeedtest(t),
				`SPEEDTEST_OOKLA_ARGS=["--scenario","timeout"]`,
				"SPEEDTEST_FAKE_TIMEOUT_READY=" + ready,
				"SPEEDTEST_FAKE_VERSION_DELAY=" + os.Getenv("SPEEDTEST_FAKE_VERSION_DELAY"),
			}
			if coverDir := os.Getenv("GOCOVERDIR"); coverDir != "" {
				absCoverDir, err := filepath.Abs(coverDir)
				if err != nil {
					t.Fatalf("resolve GOCOVERDIR %q: %v", coverDir, err)
				}
				cmd.Env = append(cmd.Env, "GOCOVERDIR="+absCoverDir)
			}
			var out safeLog
			cmd.Stdout = &out
			cmd.Stderr = &out
			interruptAgent(t, cmd, ready, sig, center, timeline)
			checkSignalLog(t, out.String())
			spool, err := report.Open(report.SpoolConfig{Dir: filepath.Join(dir, "spool")}, nil)
			if err != nil {
				t.Fatal("spool could not reopen", err)
			}
			defer func() { _ = spool.Close() }()
			rows, err := spool.Peek(10)
			if err != nil || len(rows) != 1 || rows[0].Status != "failed" {
				t.Fatal("interrupted measurement not durable", err)
			}
			timeline.mark("spool_persisted")
		})
	}
}

func interruptAgent(t *testing.T, cmd *exec.Cmd, ready string, sig os.Signal, center *testutil.Center, timeline *signalTimeline) {
	t.Helper()
	// Bound the copy goroutines even if a descendant inherits the log pipe.
	cmd.WaitDelay = 100 * time.Millisecond
	stop, err := startSignalHelper(cmd)
	if err != nil {
		t.Fatal(err)
	}
	timeline.mark("child_started")
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	defer func() {
		failed := t.Failed()
		// Always reap the private group; after a clean stop any survivor is leaked child work.
		if err := stop(done); err != nil {
			timeline.mark("group_cleanup_failed")
			if failed {
				t.Logf("stop during cleanup: %v", err)
			} else {
				t.Errorf("child work outlived the agent: %v", err)
			}
		} else {
			timeline.mark("group_reaped")
		}
		// Join the sole waiter even if a readiness or shutdown assertion failed.
		<-done
	}()
	// The scheduler announces a test before launching the CLI.
	if err := awaitEngineReady(ready, 5*time.Second, func() {
		observeSignalCenter(center, timeline)
	}); err != nil {
		t.Fatal(err)
	}
	timeline.mark("engine_ready")
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	timeline.mark("signal_sent")
	select {
	case <-done:
		timeline.mark("agent_wait_returned")
		if waitErr != nil {
			t.Fatal(waitErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not stop")
	}
}

func observeSignalCenter(center *testutil.Center, timeline *signalTimeline) {
	if len(center.Heartbeats()) > 0 {
		timeline.mark("heartbeat_observed")
	}
	if len(center.Acks()) > 0 {
		timeline.mark("ack_observed")
	}
}

// awaitEngineReady preserves the first readiness failure for the diagnostic
// control while retaining the production signal test's original five-second limit.
func awaitEngineReady(ready string, window time.Duration, observe func()) error {
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		if observe != nil {
			observe()
		}
		if _, err := os.Stat(ready); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("fake engine readiness: %w", err)
		}
		time.Sleep(time.Millisecond)
	}
	return fmt.Errorf("fake engine did not start within %s", window)
}

type signalTimeline struct {
	started time.Time
	marks   []string
	seen    map[string]bool
}

func newSignalTimeline() *signalTimeline {
	return &signalTimeline{started: time.Now(), seen: make(map[string]bool)}
}

func (s *signalTimeline) mark(label string) {
	if s.seen[label] {
		return
	}
	s.seen[label] = true
	s.marks = append(s.marks, fmt.Sprintf("%s=%d", label, time.Since(s.started).Microseconds()))
}

func (s *signalTimeline) report(t *testing.T) {
	t.Helper()
	t.Logf("signal_timeline_us %s", strings.Join(s.marks, " "))
}

func checkSignalLog(t *testing.T, log string) {
	t.Helper()
	if !strings.Contains(log, "speed test started") || !strings.Contains(log, "agent stopped") || strings.Contains(log, "test-node-credential") {
		t.Fatal("missing lifecycle messages or exposed fixture credential")
	}
}
