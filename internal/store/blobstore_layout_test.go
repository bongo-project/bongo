package store

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// plantLegacy writes data at the one-level path and returns its hash.
func plantLegacy(t *testing.T, bs *BlobStore, data []byte, mtime time.Time) string {
	t.Helper()
	h := sha256Hex(data)
	p := bs.legacyBlobPath(h)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return h
}

// plantCurrent writes data at the two-level path.
func plantCurrent(t *testing.T, bs *BlobStore, data []byte, mtime time.Time) string {
	t.Helper()
	h := sha256Hex(data)
	p := bs.blobPath(h)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestBlobReadsFollowLegacyPath(t *testing.T) {
	bs := newTestBlobStore(t)
	data := []byte("legacy body")
	old := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	h := plantLegacy(t, bs, data, old)

	if !bs.Exists(h) {
		t.Fatal("Exists: legacy blob not found")
	}
	rc, err := bs.Get(h)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != string(data) {
		t.Fatalf("Get content %q", got)
	}
	mt, size, err := bs.Stat(h)
	if err != nil || !mt.Equal(old) || size != int64(len(data)) {
		t.Fatalf("Stat = %v %d %v", mt, size, err)
	}
	if s, err := bs.Size(h); err != nil || s != int64(len(data)) {
		t.Fatalf("Size = %d %v", s, err)
	}
	if mt, err := bs.ModTime(h); err != nil || !mt.Equal(old) {
		t.Fatalf("ModTime = %v %v", mt, err)
	}
	if ok, err := bs.Verify(h); err != nil || !ok {
		t.Fatalf("Verify = %v %v", ok, err)
	}
}

func TestBlobPutOfLegacyBlobIsDedupHit(t *testing.T) {
	bs := newTestBlobStore(t)
	data := []byte("legacy dedup")
	old := time.Now().Add(-3 * time.Hour)
	h := plantLegacy(t, bs, data, old)

	got, err := bs.Put(data)
	if err != nil || got != h {
		t.Fatalf("Put = %q %v", got, err)
	}
	if _, err := os.Stat(bs.blobPath(h)); !os.IsNotExist(err) {
		t.Fatalf("a second copy was written at the new path (err %v)", err)
	}
	mt, _ := bs.ModTime(h)
	if time.Since(mt) > time.Minute {
		t.Fatalf("legacy mtime not refreshed: %v", mt)
	}
}

func TestBlobPutWritesTwoLevelPath(t *testing.T) {
	bs := newTestBlobStore(t)
	h, err := bs.Put([]byte("new layout"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bs.blobDir, h[:2], h[2:4], h)); err != nil {
		t.Fatalf("not at the two-level path: %v", err)
	}
	if _, err := os.Stat(bs.legacyBlobPath(h)); !os.IsNotExist(err) {
		t.Fatalf("legacy path populated: %v", err)
	}
	h2, _, err := bs.PutReader(strings.NewReader("streamed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bs.blobPath(h2)); err != nil {
		t.Fatalf("PutReader not at the two-level path: %v", err)
	}
}

func TestBlobDeleteRemovesLegacyAndCurrent(t *testing.T) {
	bs := newTestBlobStore(t)
	data := []byte("both copies")
	old := time.Now().Add(-3 * time.Hour)
	h := plantLegacy(t, bs, data, old)
	plantCurrent(t, bs, data, old)
	ok, err := bs.DeleteIfNotModifiedSince(h, time.Now().Add(-time.Hour))
	if err != nil || !ok {
		t.Fatalf("DeleteIfNotModifiedSince = %v %v", ok, err)
	}
	if bs.Exists(h) {
		t.Fatal("a copy survived")
	}

	h2 := plantLegacy(t, bs, []byte("legacy only"), old)
	plantCurrent(t, bs, []byte("legacy only"), old)
	if err := bs.Delete(h2); err != nil || bs.Exists(h2) {
		t.Fatalf("Delete of both copies: %v exists=%v", err, bs.Exists(h2))
	}
}

func TestBlobDeleteSparesWhenAnyCopyIsYoung(t *testing.T) {
	bs := newTestBlobStore(t)
	data := []byte("young copy")
	old := time.Now().Add(-3 * time.Hour)
	h := plantLegacy(t, bs, data, old)
	plantCurrent(t, bs, data, time.Now())
	ok, err := bs.DeleteIfNotModifiedSince(h, time.Now().Add(-time.Hour))
	if err != nil || ok {
		t.Fatalf("a blob with a young copy must be spared: %v %v", ok, err)
	}
	if !bs.Exists(h) {
		t.Fatal("young copy was removed")
	}
}

// TestBlobWalkIsBounded pins the structural memory bound: a walk over blobs in
// both layouts sees each hash once and never holds more than a few batches of
// directory entries, however many blobs there are.
func TestBlobWalkIsBounded(t *testing.T) {
	bs := newTestBlobStore(t)
	bs.walkBatch = 64
	const n = 5000
	want := map[string]bool{}
	old := time.Now().Add(-time.Hour)
	for i := range n {
		data := []byte(fmt.Sprintf("blob-%d", i))
		if i%2 == 0 {
			want[plantLegacy(t, bs, data, old)] = true
			continue
		}
		h, err := bs.Put(data)
		if err != nil {
			t.Fatal(err)
		}
		want[h] = true
	}
	seen := map[string]int{}
	legacy := 0
	err := bs.Walk(context.Background(), func(b BlobInfo) error {
		seen[b.Hash]++
		if b.Legacy {
			legacy++
		}
		if b.Size == 0 || b.ModTime.IsZero() {
			t.Errorf("incomplete BlobInfo for %s", b.Hash)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != n || legacy != n/2 {
		t.Fatalf("saw %d hashes (%d legacy), want %d (%d)", len(seen), legacy, n, n/2)
	}
	for h, c := range seen {
		if c != 1 || !want[h] {
			t.Fatalf("hash %s seen %d times", h, c)
		}
	}
	// Three directory levels can each hold one batch.
	if peak := bs.peakHeld.Load(); peak == 0 || peak > 3*64 {
		t.Fatalf("peak entries held = %d, want 1..%d", peak, 3*64)
	}
	if bs.held.Load() != 0 {
		t.Fatalf("held counter not released: %d", bs.held.Load())
	}
}

func TestBlobWalkSkipsStrayNames(t *testing.T) {
	bs := newTestBlobStore(t)
	h, _ := bs.Put([]byte("real"))
	_ = os.WriteFile(filepath.Join(bs.blobDir, h[:2], "notahash"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(bs.blobDir, layoutMarker), []byte("2"), 0o600)
	_ = os.MkdirAll(filepath.Join(bs.blobDir, "zz"), 0o750)
	got, err := bs.List()
	if err != nil || len(got) != 1 || got[0] != h {
		t.Fatalf("List = %v %v", got, err)
	}
}

func TestBlobWalkStopsOnContext(t *testing.T) {
	bs := newTestBlobStore(t)
	for i := range 20 {
		if _, err := bs.Put([]byte(fmt.Sprint("c", i))); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := bs.Walk(ctx, func(BlobInfo) error { return nil }); err == nil {
		t.Fatal("cancelled walk returned nil")
	}
}

func TestMigrateLayout(t *testing.T) {
	bs := newTestBlobStore(t)
	bs.migratePace = 0
	old := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	hashes := map[string]bool{}
	for i := range 300 {
		hashes[plantLegacy(t, bs, []byte(fmt.Sprint("m", i)), old)] = true
	}
	cur, _ := bs.Put([]byte("already current"))

	moved, err := bs.MigrateLayout(context.Background())
	if err != nil || moved != 300 {
		t.Fatalf("MigrateLayout = %d %v", moved, err)
	}
	for h := range hashes {
		if _, err := os.Stat(bs.blobPath(h)); err != nil {
			t.Fatalf("blob %s not at the new path: %v", h, err)
		}
		if _, err := os.Stat(bs.legacyBlobPath(h)); !os.IsNotExist(err) {
			t.Fatalf("legacy copy of %s remains", h)
		}
		if mt, _ := bs.ModTime(h); !mt.Equal(old) {
			t.Fatalf("mtime changed by the move: %v", mt)
		}
	}
	if !bs.Exists(cur) || !bs.LayoutMigrated() {
		t.Fatal("current blob lost or marker missing")
	}
	// Idempotent, and a store with the marker skips the walk.
	if moved, err := bs.MigrateLayout(context.Background()); err != nil || moved != 0 {
		t.Fatalf("second MigrateLayout = %d %v", moved, err)
	}
}

func TestMigrateLayoutMarkerOnlyAfterCleanPass(t *testing.T) {
	bs := newTestBlobStore(t)
	bs.migratePace = 0
	plantLegacy(t, bs, []byte("x"), time.Now().Add(-time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := bs.MigrateLayout(ctx); err == nil {
		t.Fatal("cancelled migrate returned nil")
	}
	if bs.LayoutMigrated() {
		t.Fatal("marker written after an interrupted pass")
	}
}

func TestMigrateLayoutBothCopiesKeepsLaterMtime(t *testing.T) {
	bs := newTestBlobStore(t)
	bs.migratePace = 0
	data := []byte("both")
	older := time.Now().Add(-5 * time.Hour).Truncate(time.Second)
	newer := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	h := plantLegacy(t, bs, data, newer)
	plantCurrent(t, bs, data, older)
	if _, err := bs.MigrateLayout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bs.legacyBlobPath(h)); !os.IsNotExist(err) {
		t.Fatal("legacy copy remains")
	}
	fi, err := os.Stat(bs.blobPath(h))
	if err != nil || !fi.ModTime().Equal(newer) {
		t.Fatalf("survivor %v err %v, want mtime %v", fi, err, newer)
	}
}

// TestMigrateLayoutConcurrentWithGCAndPut runs the mover against the GC's
// conditional delete and dedup writes. A young blob must never be lost.
func TestMigrateLayoutConcurrentWithGCAndPut(t *testing.T) {
	bs := newTestBlobStore(t)
	bs.migratePace = 0
	old := time.Now().Add(-3 * time.Hour)
	var youngData, oldData [][]byte
	for i := range 200 {
		youngData = append(youngData, []byte(fmt.Sprint("young", i)))
		oldData = append(oldData, []byte(fmt.Sprint("old", i)))
	}
	young := make([]string, len(youngData))
	for i, d := range youngData {
		young[i] = plantLegacy(t, bs, d, time.Now())
	}
	for _, d := range oldData {
		plantLegacy(t, bs, d, old)
	}
	cutoff := time.Now().Add(-time.Hour)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if _, err := bs.MigrateLayout(context.Background()); err != nil {
			t.Errorf("MigrateLayout: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		for _, d := range append(append([][]byte{}, oldData...), youngData...) {
			if _, err := bs.DeleteIfNotModifiedSince(sha256Hex(d), cutoff); err != nil {
				t.Errorf("delete: %v", err)
			}
		}
	}()
	var putHashes []string
	var mu sync.Mutex
	go func() {
		defer wg.Done()
		for _, d := range oldData[:50] {
			h, err := bs.Put(d)
			if err != nil {
				t.Errorf("put: %v", err)
				continue
			}
			mu.Lock()
			putHashes = append(putHashes, h)
			mu.Unlock()
		}
	}()
	wg.Wait()

	for i, h := range young {
		if !bs.Exists(h) {
			t.Fatalf("young blob %d lost", i)
		}
	}
	// A Put that returned before the delete ran refreshed the mtime, so the
	// delete spared it. The only blobs Put may leave absent are those the
	// delete removed before Put looked, and then Put rewrote them.
	for _, h := range putHashes {
		if !bs.Exists(h) {
			t.Fatalf("blob %s written by Put is missing", h)
		}
	}
}

func TestBlobStatsCounters(t *testing.T) {
	bs := newTestBlobStore(t)
	if _, _, known := bs.Stats(); !known {
		t.Fatal("a new, empty store must know its totals")
	}
	a, _ := bs.Put([]byte("aaaa"))
	_, _ = bs.Put([]byte("aaaa")) // dedup: not counted twice
	b, _, _ := bs.PutReader(strings.NewReader("bbbbbb"))
	if c, sz, _ := bs.Stats(); c != 2 || sz != 10 {
		t.Fatalf("after puts: %d %d", c, sz)
	}
	if err := bs.Delete(a); err != nil {
		t.Fatal(err)
	}
	if c, sz, _ := bs.Stats(); c != 1 || sz != 6 {
		t.Fatalf("after delete: %d %d", c, sz)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(bs.blobPath(b), old, old)
	if ok, err := bs.DeleteIfNotModifiedSince(b, time.Now()); err != nil || !ok {
		t.Fatalf("gc delete: %v %v", ok, err)
	}
	if c, sz, _ := bs.Stats(); c != 0 || sz != 0 {
		t.Fatalf("after gc delete: %d %d", c, sz)
	}
	// A pre-existing store is unknown until seeded.
	dir := t.TempDir()
	first, _ := NewBlobStore(dir)
	_, _ = first.Put([]byte("x"))
	second, _ := NewBlobStore(dir)
	if _, _, known := second.Stats(); known {
		t.Fatal("a store with blobs on disk must not claim known totals")
	}
	c, sz, err := second.WalkTotals(context.Background())
	if err != nil || c != 1 || sz != 1 {
		t.Fatalf("WalkTotals = %d %d %v", c, sz, err)
	}
	second.SeedStats(c, sz)
	if c, sz, known := second.Stats(); !known || c != 1 || sz != 1 {
		t.Fatalf("after seed: %d %d %v", c, sz, known)
	}
}
