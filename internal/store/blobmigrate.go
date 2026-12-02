package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// maxLayoutPasses bounds the repeat passes MigrateLayout makes while the walk
// keeps finding blobs to move (a directory read while entries are renamed out
// of it can miss some).
const maxLayoutPasses = 4

// LayoutMigrated reports whether a previous MigrateLayout found no blob at the
// legacy path. Reads fall back to the legacy path regardless; this only lets
// start-up skip the walk.
func (bs *BlobStore) LayoutMigrated() bool {
	_, err := os.Stat(filepath.Join(bs.blobDir, layoutMarker))
	return err == nil
}

// MigrateLayout moves every blob from blobs/{2 hex}/{hash} to
// blobs/{2 hex}/{2 hex}/{hash} and returns how many it moved. It runs in the
// background on a live store.
//
// Each move takes bs.mu, the lock shared with the dedup touch and the GC's
// conditional delete, so the three never interleave on one blob: a rename
// keeps the mtime, and a delete that wins the lock either removes the blob
// (and a writer's next Put rewrites it) or finds it already moved and removes
// that copy. When a writer already created the blob at the new path, the older
// copy is removed after the newer mtime is kept on the survivor. The lock is
// held for one blob, never across a directory.
//
// A rename is atomic on one filesystem, so a crash leaves each blob at one
// path or, before the directory entry is synced, at its legacy path (still
// readable) or at both (the next pass keeps one). The marker is written only
// after a pass finds nothing left to move.
func (bs *BlobStore) MigrateLayout(ctx context.Context) (moved int, err error) {
	if bs.LayoutMigrated() {
		return 0, nil
	}
	for range maxLayoutPasses {
		n, err := bs.migratePass(ctx)
		moved += n
		if err != nil {
			return moved, err
		}
		if n == 0 {
			return moved, bs.writeLayoutMarker()
		}
	}
	return moved, nil
}

func (bs *BlobStore) migratePass(ctx context.Context) (int, error) {
	moved := 0
	err := bs.walkTop(ctx, func(top string) error {
		// Each legacy blob is moved as the walk reaches it, so nothing is
		// collected: memory stays at one directory batch whatever the size
		// of the store. A directory read while entries are renamed out of it
		// may skip some; the next pass finds them.
		err := bs.walkTopDir(ctx, top, func(b BlobInfo) error {
			if !b.Legacy {
				return nil
			}
			ok, err := bs.migrateOne(b.Hash)
			if ok {
				moved++
			}
			return err
		})
		if err != nil {
			return err
		}
		if bs.migratePace > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(bs.migratePace):
			}
		}
		return nil
	})
	return moved, err
}

// migrateOne moves one blob under bs.mu and reports whether a legacy copy was
// moved or merged.
func (bs *BlobStore) migrateOne(hash string) (bool, error) {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	legacy, current := bs.legacyBlobPath(hash), bs.blobPath(hash)
	lfi, err := os.Lstat(legacy)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat legacy blob: %w", err)
	}
	if !lfi.Mode().IsRegular() {
		return false, nil
	}
	if nfi, err := os.Stat(current); err == nil {
		// Both exist: a writer won. Keep the later mtime on the survivor so
		// the GC grace of the newer reference still covers it.
		if lfi.ModTime().After(nfi.ModTime()) {
			if err := os.Chtimes(current, lfi.ModTime(), lfi.ModTime()); err != nil {
				return false, fmt.Errorf("keeping later blob mtime: %w", err)
			}
		}
		if err := os.Remove(legacy); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("removing duplicate legacy blob: %w", err)
		}
		bs.count.Add(-1)
		bs.bytes.Add(-lfi.Size())
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(current), 0o750); err != nil {
		return false, fmt.Errorf("creating blob directory: %w", err)
	}
	if err := os.Rename(legacy, current); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("moving blob: %w", err)
	}
	return true, nil
}

func (bs *BlobStore) writeLayoutMarker() error {
	tmp, err := os.CreateTemp(bs.tmpDir, "layout-*")
	if err != nil {
		return fmt.Errorf("creating layout marker: %w", err)
	}
	name := tmp.Name()
	if _, err := tmp.WriteString("2\n"); err != nil {
		return errors.Join(fmt.Errorf("writing layout marker: %w", err), tmp.Close(), cleanupTempFile(name))
	}
	if err := tmp.Close(); err != nil {
		return errors.Join(fmt.Errorf("closing layout marker: %w", err), cleanupTempFile(name))
	}
	if err := os.Rename(name, filepath.Join(bs.blobDir, layoutMarker)); err != nil {
		return errors.Join(fmt.Errorf("publishing layout marker: %w", err), cleanupTempFile(name))
	}
	return nil
}
