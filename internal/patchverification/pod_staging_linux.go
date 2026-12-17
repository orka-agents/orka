//go:build linux

package patchverification

import (
	"os"
	"syscall"
)

func checkRootOwnedFileInfo(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && stat.Gid == 0
}
