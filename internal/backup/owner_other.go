//go:build !unix

package backup

import "os"

// checkOwnership refuses a directory whose mode lets its group or everyone
// write. Ownership is not checked on this platform.
func checkOwnership(dir string, info os.FileInfo) error {
	if info.Mode().Perm()&0o022 != 0 {
		return invalidDir("%s is writable by its group or by everyone; use mode 0700", dir)
	}
	return nil
}
