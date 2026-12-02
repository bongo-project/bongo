//go:build linux

package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// fsMagic maps statfs f_type to a name. Only the types a data directory is
// likely to sit on are named; the rest print as hex.
var fsMagic = map[int64]string{
	0xEF53:     "ext4",
	0x58465342: "xfs",
	0x9123683E: "btrfs",
	0x2FC12FC1: "zfs",
	0x01021994: "tmpfs",
	0xF2F52010: "f2fs",
}

func fsInfo(path string) (fsType string, blockSize, avail int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return "", 0, 0, fmt.Errorf("statfs %s: %w", path, err)
	}
	name, ok := fsMagic[int64(st.Type)]
	if !ok {
		name = fmt.Sprintf("0x%x", int64(st.Type))
	}
	// #nosec G115 -- a block size and a free-block count fit int64 on any real disk.
	return name, int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}

func cpuModel() string {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
