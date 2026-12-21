//go:build !linux

package main

import (
	"errors"
	"os"
	"os/exec"
)

func startSignalHelper(cmd *exec.Cmd) (func(<-chan struct{}) error, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func(<-chan struct{}) error {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		return nil
	}, nil
}
