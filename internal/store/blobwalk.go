package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BlobInfo describes one stored blob as seen by Walk.
type BlobInfo struct {
	Hash    string
	ModTime time.Time
	Size    int64
	// Legacy is true when the blob sits at the one-level path
	// blobs/{2 hex}/{hash} and has not been moved to the two-level layout.
	Legacy bool
}

// blobPath is the current location of a blob: blobs/{h[0:2]}/{h[2:4]}/{h}.
func (bs *BlobStore) blobPath(hash string) string {
	if len(hash) < 4 {
		return filepath.Join(bs.blobDir, hash)
	}
	return filepath.Join(bs.blobDir, hash[:2], hash[2:4], hash)
}

// legacyBlobPath is where blobs lived before the two-level fan-out. It stays
// readable until the layout pass has moved every blob.
func (bs *BlobStore) legacyBlobPath(hash string) string {
	if len(hash) < 2 {
		return filepath.Join(bs.blobDir, hash)
	}
	return filepath.Join(bs.blobDir, hash[:2], hash)
}

// try runs fn against the current path, then the legacy one, then the current
// one again. The third attempt covers the mover renaming the blob between the
// first two: once the rename has happened the current path always holds it.
// Only a not-exist error moves on to the next path.
func (bs *BlobStore) try(hash string, fn func(path string) error) error {
	newPath := bs.blobPath(hash)
	var err error
	for _, p := range [3]string{newPath, bs.legacyBlobPath(hash), newPath} {
		if err = fn(p); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return err
}

func (bs *BlobStore) statBlob(hash string) (fs.FileInfo, error) {
	var fi fs.FileInfo
	err := bs.try(hash, func(p string) error {
		var statErr error
		fi, statErr = os.Stat(p)
		return statErr
	})
	return fi, err
}

func (bs *BlobStore) noteAdded(size int64) {
	bs.count.Add(1)
	bs.bytes.Add(size)
}

func (bs *BlobStore) noteRemoved(size int64) {
	bs.count.Add(-1)
	bs.bytes.Add(-size)
}

// Stats returns the number of blobs and their combined size from counters
// kept as blobs are written and removed, so it never touches the disk. known
// is false until a full walk (SeedStats, or a GC pass) has set the baseline.
// The figures drift between walks: a rename that replaces an existing file is
// not noticed. Use them for display and gauges, never for a decision.
func (bs *BlobStore) Stats() (count int, totalSize int64, known bool) {
	c, b := bs.count.Load(), bs.bytes.Load()
	if c < 0 {
		c = 0
	}
	if b < 0 {
		b = 0
	}
	return int(c), b, bs.seeded.Load()
}

// SeedStats replaces the counters with figures measured by a full walk.
func (bs *BlobStore) SeedStats(count int, totalSize int64) {
	bs.count.Store(int64(count))
	bs.bytes.Store(totalSize)
	bs.seeded.Store(true)
}

// batchHold records n directory entries held in memory and returns the
// release function. peakHeld is the test seam for the memory bound.
func (bs *BlobStore) batchHold(n int) func() {
	cur := bs.held.Add(int64(n))
	for {
		peak := bs.peakHeld.Load()
		if cur <= peak || bs.peakHeld.CompareAndSwap(peak, cur) {
			break
		}
	}
	return func() { bs.held.Add(-int64(n)) }
}

// readDirBatches calls fn for each chunk of at most bs.walkBatch entries of
// dir. A directory that vanished mid-walk is skipped.
func (bs *BlobStore) readDirBatches(ctx context.Context, dir string, fn func([]fs.DirEntry) error) error {
	f, err := os.Open(dir) // #nosec G304 -- dir is built from the blob directory and hex names read from it
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("opening %s: %w", filepath.Base(dir), err)
	}
	defer f.Close()
	n := bs.walkBatch
	if n <= 0 {
		n = defaultWalkBatch
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := f.ReadDir(n)
		if len(entries) > 0 {
			release := bs.batchHold(len(entries))
			ferr := fn(entries)
			release()
			if ferr != nil {
				return ferr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", filepath.Base(dir), err)
		}
	}
}

func isHexPair(name string) bool {
	if len(name) != 2 {
		return false
	}
	for i := range 2 {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Walk visits every stored blob in both layouts, one directory batch at a
// time, so memory is bounded by the batch size and not by the number of blobs.
// A blob that moves or vanishes while the walk runs may be seen twice or not
// at all; callers treat the walk as a snapshot that can only delay a deletion.
// A callback error stops the walk and is returned.
func (bs *BlobStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	return bs.walkTop(ctx, func(top string) error {
		return bs.walkTopDir(ctx, top, fn)
	})
}

// walkTop calls fn for each two-hex directory directly under the blob root.
// Anything else there (tmp, the layout marker) is skipped.
func (bs *BlobStore) walkTop(ctx context.Context, fn func(top string) error) error {
	return bs.readDirBatches(ctx, bs.blobDir, func(entries []fs.DirEntry) error {
		for _, e := range entries {
			if !e.IsDir() || !isHexPair(e.Name()) {
				continue
			}
			if err := fn(e.Name()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (bs *BlobStore) walkTopDir(ctx context.Context, top string, fn func(BlobInfo) error) error {
	topPath := filepath.Join(bs.blobDir, top)
	return bs.readDirBatches(ctx, topPath, func(entries []fs.DirEntry) error {
		for _, e := range entries {
			name := e.Name()
			switch {
			case e.IsDir() && isHexPair(name):
				if err := bs.walkLeaf(ctx, top, name, fn); err != nil {
					return err
				}
			case !e.IsDir() && IsValidHash(name) && strings.HasPrefix(name, top):
				if err := emitBlob(e, name, true, fn); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (bs *BlobStore) walkLeaf(ctx context.Context, top, sub string, fn func(BlobInfo) error) error {
	prefix := top + sub
	return bs.readDirBatches(ctx, filepath.Join(bs.blobDir, top, sub), func(entries []fs.DirEntry) error {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !IsValidHash(name) || !strings.HasPrefix(name, prefix) {
				continue
			}
			if err := emitBlob(e, name, false, fn); err != nil {
				return err
			}
		}
		return nil
	})
}

func emitBlob(e fs.DirEntry, hash string, legacy bool, fn func(BlobInfo) error) error {
	fi, err := e.Info()
	if err != nil {
		// Renamed or removed since the directory was read.
		return nil
	}
	return fn(BlobInfo{Hash: hash, ModTime: fi.ModTime(), Size: fi.Size(), Legacy: legacy})
}

// List returns every blob hash. It holds them all, so it exists for tests and
// small tools; the GC and Stats use Walk.
func (bs *BlobStore) List() ([]string, error) {
	var hashes []string
	seen := map[string]bool{}
	err := bs.Walk(context.Background(), func(b BlobInfo) error {
		if !seen[b.Hash] {
			seen[b.Hash] = true
			hashes = append(hashes, b.Hash)
		}
		return nil
	})
	return hashes, err
}

// WalkTotals walks the store and returns the blob count and combined size,
// counting a hash once is not attempted: the figure is a baseline for Stats.
func (bs *BlobStore) WalkTotals(ctx context.Context) (count int, totalSize int64, err error) {
	err = bs.Walk(ctx, func(b BlobInfo) error {
		count++
		totalSize += b.Size
		return nil
	})
	return count, totalSize, err
}
