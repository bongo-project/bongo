package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

// ErrorClass names the kind of an unexpected error without its text, for logs
// and the restore's partial-result body: a context end, low disk, a
// filesystem error by operation and errno, or the Go type of the innermost
// error. The text is never used: it can hold paths under the backup
// directory (user ids, blob names) and, from libraries, key text.
func ErrorClass(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, ErrLowDisk):
		return "low_disk"
	}
	var errno syscall.Errno
	hasErrno := errors.As(err, &errno)
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		if hasErrno {
			return "fs_" + pe.Op + ":" + errno.Error()
		}
		return "fs_" + pe.Op
	}
	if hasErrno {
		// An errno's text is fixed ("no space left on device"); it never
		// carries input.
		return "errno:" + errno.Error()
	}
	inner := err
	for {
		next := errors.Unwrap(inner)
		if next == nil {
			break
		}
		inner = next
	}
	return fmt.Sprintf("%T", inner)
}
