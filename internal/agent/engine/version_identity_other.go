//go:build !linux

package engine

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
)

// Platforms without supported process identity inspection keep the reported version.
func configuredExecutable(context.Context, *exec.Cmd) fs.FileInfo { return nil }
func observedExecutable(int, fs.FileInfo) *os.File                { return nil }
func sameChangeTime(fs.FileInfo, fs.FileInfo) bool                { return false }
func duplicateExecutable(*os.File) (*os.File, error)              { return nil, os.ErrInvalid }
func versionCommand(ctx context.Context, _ *os.File) *exec.Cmd {
	return exec.CommandContext(ctx, "")
}
