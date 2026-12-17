//go:build !linux

package main

import "os/exec"

func startSignalHelper(cmd *exec.Cmd) (func(<-chan struct{}) error, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func(<-chan struct{}) error { return cmd.Process.Kill() }, nil
}
