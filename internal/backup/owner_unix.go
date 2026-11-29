//go:build unix

package backup

import (
	"os"
	"syscall"
)

// serverUID is the uid a backup directory must belong to. A variable so a
// test can stand in for another owner without root.
var serverUID = os.Getuid

// checkOwnership refuses a backup directory that another user owns or that
// its group or everyone may write to: either would let someone else plant
// files (a blob under a valid name, a manifest) that a later run or restore
// reads.
func checkOwnership(dir string, info os.FileInfo) error {
	if info.Mode().Perm()&0o022 != 0 {
		return invalidDir("%s is writable by its group or by everyone (mode %#o); use mode 0700", dir, info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return invalidDir("cannot read the owner of %s", dir)
	}
	if uid := serverUID(); uid >= 0 && int64(st.Uid) != int64(uid) {
		return invalidDir("%s is not owned by the server's user (uid %d)", dir, uid)
	}
	return nil
}
