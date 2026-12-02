//go:build unix

package main

import (
	"io/fs"
	"syscall"
)

// statBlockUnit is the unit of Stat_t.Blocks on every unix this tool runs on.
const statBlockUnit = 512

// fileAllocated returns the bytes the file system has allocated for the file
// (blocks times 512), which is what the disk costs and what `du` reports.
func fileAllocated(info fs.FileInfo) (int64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Blocks * statBlockUnit, true
}

// fileIdentity returns the device and inode, so a hard link is counted once.
func fileIdentity(info fs.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	// #nosec G115 -- device and inode numbers are identifiers, not sizes.
	return uint64(st.Dev), uint64(st.Ino), true
}
