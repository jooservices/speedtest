//go:build linux

package main

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// Only the agent receives the tested signal. On failure kill the entire private
// group, since a blocked helper cannot cancel its fake engine.
func startSignalHelper(cmd *exec.Cmd) (func(<-chan struct{}) error, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	group := cmd.Process.Pid
	return func(done <-chan struct{}) error {
		// An empty group means the agent and its children are gone.
		if syscall.Kill(-group, 0) == syscall.ESRCH {
			return nil
		}
		if syscall.Kill(-group, syscall.SIGTERM) == nil {
			select {
			case <-done:
			case <-time.After(100 * time.Millisecond):
			}
		}
		if err := syscall.Kill(-group, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
			return err
		}
		return errors.New("agent process group was still running")
	}, nil
}
