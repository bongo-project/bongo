//go:build darwin

package main

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"
)

// fsInfo describes the file system holding path: its type name, block size and
// the bytes available to this user.
func fsInfo(path string) (fsType string, blockSize, avail int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return "", 0, 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	name := make([]byte, 0, len(st.Fstypename))
	for _, c := range st.Fstypename {
		if c == 0 {
			break
		}
		name = append(name, byte(c)) // #nosec G115 -- a C char
	}
	// #nosec G115 -- a block size and a free-block count fit int64 on any real disk.
	return string(name), int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}

func cpuModel() string {
	out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
