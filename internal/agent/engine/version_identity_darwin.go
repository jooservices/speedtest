package engine

import (
	"io/fs"
	"syscall"
)

func sameChangeTime(a, b fs.FileInfo) bool {
	first, firstOK := a.Sys().(*syscall.Stat_t)
	second, secondOK := b.Sys().(*syscall.Stat_t)
	return firstOK && secondOK && first.Ctimespec == second.Ctimespec
}
