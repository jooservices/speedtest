//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/agent/testutil"
)

// A missing marker must retain the readiness failure and reap the owned child
// instead of turning cleanup into the primary diagnostic.
func TestAgentSignalMissingReadyPreservesFirstFailure(t *testing.T) {
	cmd := exec.Command(testutil.BuildFakeSpeedtest(t), "--scenario", "timeout")
	cmd.Env = []string{"GOMAXPROCS=2"}
	stop, err := startSignalHelper(cmd)
	if err != nil {
		t.Fatal(err)
	}
	timeline := newSignalTimeline()
	timeline.mark("child_started")
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	ready := filepath.Join(t.TempDir(), "never-created")
	first := awaitEngineReady(ready, 5*time.Second, nil)
	timeline.mark("ready_window_closed")
	// The helper reports the initially live group, which is expected when
	// readiness is deliberately absent. It still kills and reaps the child.
	_ = stop(done)
	<-done
	if err := syscall.Kill(-cmd.Process.Pid, 0); err != syscall.ESRCH {
		t.Fatalf("owned group survived missing-ready cleanup: %v", err)
	}
	timeline.mark("group_reaped")
	timeline.report(t)
	if first == nil || !strings.Contains(first.Error(), "fake engine did not start") {
		t.Fatalf("first failure lost: %v", first)
	}
	if _, err := os.Stat(ready); !os.IsNotExist(err) {
		t.Fatalf("missing marker changed: %v", err)
	}
}
