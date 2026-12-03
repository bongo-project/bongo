//go:build !unix

package diskusage

import "io/fs"

func allocated(info fs.FileInfo) int64 { return info.Size() }
