//go:build !linux

package patchverification

import "os"

func checkRootOwnedFileInfo(os.FileInfo) bool {
	return false
}
