//go:build linux || darwin

package diskspace

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// FreeBytes returns the space available to unprivileged writers on the
// filesystem holding dir. It uses Bavail, not Bfree: blocks reserved for root
// are not free for the server's purposes.
func FreeBytes(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	// Bsize is int64 on linux and uint32 on darwin, hence the conversions.
	return uint64(st.Bavail) * uint64(st.Bsize), nil // #nosec G115 -- both fields are non-negative
}

// FreeInodes returns the number of free inodes on the filesystem holding dir.
// A filesystem that reports no inode total (Files == 0, as btrfs does)
// returns ErrInodesUnsupported: it has no fixed inode table to run out of.
func FreeInodes(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", dir, err)
	}
	if st.Files == 0 {
		return 0, ErrInodesUnsupported
	}
	return uint64(st.Ffree), nil // #nosec G115 -- Ffree is non-negative
}
