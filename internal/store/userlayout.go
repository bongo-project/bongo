package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// UserBucket returns the two-hex bucket directory that holds a user's
// per-user files: the first byte of sha256(user_id). User IDs are UUIDs, whose
// own leading characters are not uniform on every generator, so the bucket is
// derived from a hash. 256 buckets keep 1 million users near 4,000 entries per
// directory instead of 3 million in one.
func UserBucket(userID string) string {
	sum := sha256.Sum256([]byte(userID))
	return hex.EncodeToString(sum[:1])
}

// userFilesBatch is how many directory entries the legacy-file passes read at
// once, and userFilesPace the pause after each batch so the move does not
// compete with the foreground for the disk. A var so tests can zero it.
const userFilesBatch = 256

var userFilesPace = 5 * time.Millisecond

// forEachLegacyEntry reads dir in batches and calls fn for each entry. It stops
// at the first error from fn and between batches when ctx is done.
func forEachLegacyEntry(ctx context.Context, dir string, fn func(fs.DirEntry) error) error {
	f, err := os.Open(dir) // #nosec G304 -- dir is the manager's own users directory
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("opening %s: %w", filepath.Base(dir), err)
	}
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, rerr := f.ReadDir(userFilesBatch)
		for _, e := range entries {
			if err := fn(e); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if userFilesPace > 0 && len(entries) > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(userFilesPace):
			}
		}
		if rerr != nil {
			return fmt.Errorf("reading %s: %w", filepath.Base(dir), rerr)
		}
	}
}

// legacySQLiteID returns the user id of a legacy per-user database file name
// ({id}.db) and false for anything else, including the -wal and -shm
// sidecars, which travel with their database.
func legacySQLiteID(name string) (string, bool) {
	id, ok := strings.CutSuffix(name, ".db")
	if !ok || !IsValidUserID(id) {
		return "", false
	}
	return id, true
}

// layoutMove is what migrateUserLocked found for one user.
type layoutMove int

const (
	// layoutNothing: no legacy file to move (absent, not the expected kind of
	// file, or the legacy path is known to be empty).
	layoutNothing layoutMove = iota
	// layoutMoved: the legacy file was moved into its bucket.
	layoutMoved
	// layoutConflict: files exist at both paths. The bucketed copy is used and
	// the legacy copy is left alone; another pass would find the same thing,
	// so it is not work left to do.
	layoutConflict
)

// Layout conflict kinds, one warning flag each.
const (
	layoutKindSQLite = "sqlite"
	layoutKindSearch = "search"
)

// layoutConflictWarnedSQLite and layoutConflictWarnedSearch make the conflict
// warning fire once per kind per process, whichever kind meets a conflict
// first; the background pass reports the count of each kind separately.
var (
	layoutConflictWarnedSQLite atomic.Bool
	layoutConflictWarnedSearch atomic.Bool
)

// warnLayoutConflict warns once per kind about a user whose files exist at
// both the legacy and the bucketed location.
func warnLayoutConflict(kind string) {
	flag := &layoutConflictWarnedSQLite
	if kind == layoutKindSearch {
		flag = &layoutConflictWarnedSearch
	}
	if flag.CompareAndSwap(false, true) {
		slog.Warn("storage-layout: user files exist at both the legacy and the bucketed path; using the bucketed copy and deleting nothing",
			"kind", kind)
	}
}
