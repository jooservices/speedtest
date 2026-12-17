//go:build linux

package main

import (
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
		// Only after a failed assertion, let the helper reap its child before forcing exit.
		if syscall.Kill(-group, syscall.SIGTERM) == nil {
			select {
			case <-done:
			case <-time.After(100 * time.Millisecond):
			}
		}
		err := syscall.Kill(-group, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return nil
		}
		return err
	}, nil
}
