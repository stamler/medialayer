//go:build !unix

package core

// isMountPoint can't tell here, so a disk folder is always used.
func isMountPoint(string) bool { return true }
