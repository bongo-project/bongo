package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/store"
)

func TestRunStorageLayoutMovesBlobsAndSeedsStats(t *testing.T) {
	dir := t.TempDir()
	a, _ := blobGCTestAgent(t, dir)
	a.dataDir = dir
	old := time.Now().Add(-2 * time.Hour)
	var hashes []string
	for i := range 20 {
		hashes = append(hashes, plantLegacyBlob(t, a, bytes.Repeat([]byte{byte('a' + i)}, 100+i), old))
	}
	// A store opened over existing files does not know its totals yet.
	reopened, err := store.NewBlobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.Blobs = reopened
	if _, _, known := a.Blobs.Stats(); known {
		t.Fatal("stats known before any walk")
	}

	a.runStorageLayout(context.Background())

	for _, h := range hashes {
		if _, err := os.Stat(filepath.Join(dir, "blobs", h[:2], h[2:4], h)); err != nil {
			t.Fatalf("blob not at the two-level path: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "blobs", h[:2], h)); !os.IsNotExist(err) {
			t.Fatalf("legacy copy remains (err %v)", err)
		}
		if !a.Blobs.Exists(h) {
			t.Fatal("blob unreadable after the move")
		}
	}
	if !a.Blobs.LayoutMigrated() {
		t.Fatal("layout marker not written after a clean pass")
	}
	c, sz, known := a.Blobs.Stats()
	if !known || c != 20 || sz <= 0 {
		t.Fatalf("Stats = %d %d %v", c, sz, known)
	}
}

func TestRunStorageLayoutStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	a, _ := blobGCTestAgent(t, dir)
	a.dataDir = dir
	plantLegacyBlob(t, a, []byte("x"), time.Now().Add(-time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { a.runStorageLayout(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker ignored a cancelled context")
	}
	if a.Blobs.LayoutMigrated() {
		t.Fatal("marker written by a cancelled pass")
	}
}

// A user found in both layouts is a conflict, not unfinished work: the worker
// must finish in one pass (no five-minute retries), log the conflict counts
// once, and never log that files remain.
func TestRunStorageLayoutConflictsDoNotRetry(t *testing.T) {
	dir := t.TempDir()
	a, _ := blobGCTestAgent(t, dir)
	a.dataDir = dir
	var logs syncBuffer
	a.logger = slog.New(slog.NewTextHandler(&logs, nil))
	meta, err := store.NewMetadataManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = meta.Close() })
	search, err := store.NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = search.Close() })
	a.Metadata, a.Search = meta, search

	const id = "u-conflict"
	metaUsers := filepath.Join(dir, "metadata", "users")
	searchUsers := filepath.Join(dir, "search", "users")
	for _, d := range []string{
		filepath.Join(metaUsers, store.UserBucket(id)),
		filepath.Join(searchUsers, id),
		filepath.Join(searchUsers, store.UserBucket(id), id),
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(metaUsers, id+".db"),
		filepath.Join(metaUsers, store.UserBucket(id), id+".db"),
	} {
		if err := os.WriteFile(f, []byte("not opened by the pass"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	prev := storageLayoutRetry
	storageLayoutRetry = time.Hour // a retry would hang the test
	t.Cleanup(func() { storageLayoutRetry = prev })

	done := make(chan struct{})
	go func() { a.runStorageLayout(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("worker is waiting to retry a pass that left only conflicts")
	}

	out := logs.String()
	if strings.Contains(out, "some files remain") {
		t.Fatalf("conflicts were reported as remaining work:\n%s", out)
	}
	if n := strings.Count(out, "users found at both the legacy and the bucketed path"); n != 1 {
		t.Fatalf("conflict count logged %d times, want once:\n%s", n, out)
	}
	if !strings.Contains(out, "user_databases=1") || !strings.Contains(out, "search_indexes=1") {
		t.Fatalf("conflict counts missing from the log:\n%s", out)
	}
	for _, p := range []string{filepath.Join(metaUsers, id+".db"), filepath.Join(searchUsers, id)} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("legacy copy touched: %v", err)
		}
	}
}
