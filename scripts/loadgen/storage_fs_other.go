//go:build !darwin && !linux

package main

import "errors"

// fsInfo is unavailable here; the report asks for --storage-filesystem and the
// free-space check is skipped (avail is -1).
func fsInfo(string) (string, int64, int64, error) {
	return "", 0, -1, errors.New("file system details need linux or darwin")
}

func cpuModel() string { return "" }
