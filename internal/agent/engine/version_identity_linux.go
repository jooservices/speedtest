package engine

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"
)

func sameChangeTime(a, b fs.FileInfo) bool {
	first, firstOK := a.Sys().(*syscall.Stat_t)
	second, secondOK := b.Sys().(*syscall.Stat_t)
	return firstOK && secondOK && first.Ctim == second.Ctim
}

func configuredExecutable(ctx context.Context, cmd *exec.Cmd) fs.FileInfo {
	if cmd.Err != nil || ctx.Err() != nil {
		return nil
	}
	info, err := os.Stat(cmd.Path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return info
}

// observedExecutable opens the executable the kernel actually started. A
// script's interpreter has a different identity from the configured file.
func observedExecutable(pid int, expected fs.FileInfo) *os.File {
	if expected == nil {
		return nil
	}
	file, err := os.Open(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return nil
	}
	if !unchangedExecutable(file, expected) {
		_ = file.Close()
		return nil
	}
	return file
}

func duplicateExecutable(file *os.File) (*os.File, error) {
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
}

func versionCommand(ctx context.Context, file *os.File) *exec.Cmd {
	const inheritedFile = "/proc/self/fd/3"
	cmd := exec.CommandContext(ctx, inheritedFile, "--version")
	cmd.ExtraFiles = []*os.File{file}
	return cmd
}
