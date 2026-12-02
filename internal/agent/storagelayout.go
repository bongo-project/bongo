package agent

import (
	"context"
	"time"
)

// storageLayoutRetry is how long the layout worker waits before another pass
// when a pass could not finish (an error, or blobs left to move). A user found
// in both layouts is a conflict, not unfinished work, and never causes a
// retry. A var so tests can shorten it.
var storageLayoutRetry = 5 * time.Minute

// storageLayoutMaxPasses bounds the retries of one start. Anything still at a
// legacy path afterwards stays readable and is moved lazily on open, or by the
// next start's pass.
const storageLayoutMaxPasses = 3

// runStorageLayout moves this node's files to the current layout in the
// background: blobs to blobs/{2 hex}/{2 hex}/{hash}, per-user SQLite databases
// and search indexes into their hash buckets. The files are per node, so it
// runs on every node, not the leader only, and writes nothing to Raft. Reads
// follow both layouts until it is done, so nothing waits for it. It then seeds
// the blob counters behind BlobStore.Stats from one streaming walk. It logs
// counts only, never a hash or a user id.
func (a *Agent) runStorageLayout(ctx context.Context) {
	for pass := 1; pass <= storageLayoutMaxPasses; pass++ {
		if ctx.Err() != nil {
			return
		}
		clean, conflicts := a.storageLayoutPass(ctx)
		if clean {
			a.logLayoutConflicts(conflicts)
			break
		}
		if pass == storageLayoutMaxPasses {
			a.logger.Warn("storage-layout: some files remain at the legacy path; they stay readable and move when opened or at the next start")
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(storageLayoutRetry):
		}
	}
	a.seedBlobStats(ctx)
}

// layoutConflicts counts the users a pass found in both layouts, per kind.
type layoutConflicts struct {
	sqlite, search int
}

// logLayoutConflicts reports the conflicts of the pass that finished. It is
// called once per start, so the counts are logged once.
func (a *Agent) logLayoutConflicts(c layoutConflicts) {
	if c.sqlite == 0 && c.search == 0 {
		return
	}
	a.logger.Warn("storage-layout: users found at both the legacy and the bucketed path; the bucketed copies are used and the legacy copies are left for the operator",
		"user_databases", c.sqlite, "search_indexes", c.search)
}

// storageLayoutPass makes one pass over blobs, SQLite files and search
// indexes. It reports whether every step finished with nothing left to move,
// and how many users it found in both layouts (which does not make a pass
// unclean: another pass would find them again).
func (a *Agent) storageLayoutPass(ctx context.Context) (bool, layoutConflicts) {
	var conflicts layoutConflicts
	clean := true
	start := time.Now()
	if a.Blobs != nil && !a.Blobs.LayoutMigrated() {
		moved, err := a.Blobs.MigrateLayout(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			a.logger.Warn("storage-layout: blob move failed", "moved", moved, "error", err)
			clean = false
		case err != nil:
			return false, conflicts
		case !a.Blobs.LayoutMigrated():
			clean = false
		}
		if moved > 0 {
			a.logger.Info("storage-layout: blobs moved to the two-level layout", "moved", moved,
				"seconds", int(time.Since(start).Seconds()))
		}
	}
	if a.Metadata != nil {
		moved, n, err := a.Metadata.MigrateUserFiles(ctx)
		conflicts.sqlite = n
		if err != nil {
			if ctx.Err() != nil {
				return false, conflicts
			}
			a.logger.Warn("storage-layout: moving user databases failed", "moved", moved, "error", err)
			clean = false
		}
		if moved > 0 {
			a.logger.Info("storage-layout: user databases moved to their buckets", "moved", moved)
		}
	}
	if a.Search != nil {
		moved, n, err := a.Search.MigrateUserFiles(ctx)
		conflicts.search = n
		if err != nil {
			if ctx.Err() != nil {
				return false, conflicts
			}
			a.logger.Warn("storage-layout: moving user search indexes failed", "moved", moved, "error", err)
			clean = false
		}
		if moved > 0 {
			a.logger.Info("storage-layout: user search indexes moved to their buckets", "moved", moved)
		}
	}
	return clean, conflicts
}

// seedBlobStats sets the baseline of the blob counters from one streaming
// walk. The figures drift afterwards (see BlobStore.Stats) until the next
// blob-GC pass re-seeds them.
func (a *Agent) seedBlobStats(ctx context.Context) {
	if a.Blobs == nil {
		return
	}
	count, size, err := a.Blobs.WalkTotals(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger.Warn("storage-layout: counting blobs failed", "error", err)
		}
		return
	}
	a.Blobs.SeedStats(count, size)
	a.logger.Info("storage-layout: blob totals counted", "blobs", count, "bytes", size)
}
