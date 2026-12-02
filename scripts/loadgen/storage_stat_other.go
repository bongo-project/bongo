//go:build !unix

package main

import "io/fs"

// Off unix the allocated size and the inode are unknown: the walk falls back
// to apparent sizes and the report marks allocated figures as unknown.
func fileAllocated(fs.FileInfo) (int64, bool) { return 0, false }

func fileIdentity(fs.FileInfo) (dev, ino uint64, ok bool) { return 0, 0, false }
