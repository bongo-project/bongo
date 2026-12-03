//go:build unix

package diskusage

import (
	"io/fs"
	"syscall"
)

// allocated returns the bytes the file occupies on disk (st_blocks * 512),
// falling back to its size when the platform does not say.
func allocated(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512 // #nosec G115 -- Blocks is non-negative
	}
	return info.Size()
}
