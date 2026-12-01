//go:build unix

package core

import (
	"os"
	"syscall"
)

// isMountPoint reports whether dir is a folder on another device than
// its parent: a mounted disk.
func isMountPoint(dir string) bool {
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	parent, err := os.Stat(dir + "/..")
	if err != nil {
		return false
	}
	a, ok1 := st.Sys().(*syscall.Stat_t)
	b, ok2 := parent.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && a.Dev != b.Dev
}
