package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestClassifyPath(t *testing.T) {
	tests := []struct {
		rel  string
		want string
	}{
		{"blobs", clsBlobs},
		{"blobs/ab", clsBlobs},
		{"blobs/ab/abcdef", clsBlobs},
		{"blobs/tmp", clsBlobs},
		{"pebble/000002.log", clsPebble},
		{"pebble", clsPebble},
		{"metadata", clsSQLiteSystem},
		{"metadata/system.db", clsSQLiteSystem},
		{"metadata/system.db-wal", clsSQLiteSystem},
		{"metadata/system.db-shm", clsSQLiteSystem},
		{"metadata/users", clsSQLiteUser},
		{"metadata/users/u1.db", clsSQLiteUser},
		{"metadata/users/u1.db-wal", clsSQLiteUserWAL},
		{"metadata/users/u1.db-shm", clsSQLiteUserSHM},
		{"search", clsBleveUser},
		{"search/users", clsBleveUser},
		{"search/users/u1/store/000001.zap", clsBleveUser},
		{"search/gal", clsBleveGAL},
		{"search/gal/store/root.bolt", clsBleveGAL},
		{"spool/new/x", clsSpool},
		{"raft-snapshots/1-2/state.bin", clsRaftSnapshots},
		{"bulkload.incomplete", clsMarkers},
		{"derived-indexes.clean", clsMarkers},
		{"mystery.txt", clsOther},
		{"metadata-old/x", clsOther},
		{"blobsx", clsOther},
	}
	for _, tt := range tests {
		if got := classifyPath(tt.rel); got != tt.want {
			t.Errorf("classifyPath(%q) = %q, want %q", tt.rel, got, tt.want)
		}
	}
}

func writeSized(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWalkDataDir(t *testing.T) {
	root := t.TempDir()
	writeSized(t, filepath.Join(root, "blobs", "ab", "aa"), 100)
	writeSized(t, filepath.Join(root, "blobs", "cd", "bb"), 5000)
	writeSized(t, filepath.Join(root, "pebble", "000002.log"), 300)
	writeSized(t, filepath.Join(root, "metadata", "users", "u1.db"), 4096)
	writeSized(t, filepath.Join(root, "metadata", "users", "u1.db-wal"), 2000)
	writeSized(t, filepath.Join(root, "metadata", "users", "u1.db-shm"), 32768)
	writeSized(t, filepath.Join(root, "metadata", "system.db"), 8192)
	writeSized(t, filepath.Join(root, "search", "users", "u1", "store", "seg"), 777)
	writeSized(t, filepath.Join(root, "search", "gal", "meta"), 11)
	writeSized(t, filepath.Join(root, "derived-indexes.clean"), 8)
	writeSized(t, filepath.Join(root, "stray.bin"), 3)

	// A hard link to a Pebble table counts once; a symlink is not followed.
	if err := os.MkdirAll(filepath.Join(root, "raft-snapshots", "s1"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "pebble", "000002.log"), filepath.Join(root, "raft-snapshots", "s1", "000002.log")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	writeSized(t, filepath.Join(outside, "huge"), 1<<20)
	if err := os.Symlink(outside, filepath.Join(root, "spool")); err != nil {
		t.Fatal(err)
	}

	w, err := walkDataDir(root)
	if err != nil {
		t.Fatal(err)
	}

	wantFiles := map[string]int64{
		clsBlobs: 2, clsPebble: 1, clsSQLiteUser: 1, clsSQLiteUserWAL: 1, clsSQLiteUserSHM: 1,
		clsSQLiteSystem: 1, clsBleveUser: 1, clsBleveGAL: 1, clsMarkers: 1, clsOther: 1,
		clsSpool: 1, // the symlink itself, not what it points at
	}
	for cls, n := range wantFiles {
		if got := w.class(cls).Files; got != n {
			t.Errorf("%s files = %d, want %d", cls, got, n)
		}
	}
	if got := w.class(clsRaftSnapshots); got.Files != 0 || got.Dirs != 2 || got.LinkedSkip != 1 {
		t.Errorf("raft snapshots = %+v, want the link skipped and two directories", got)
	}
	// Fan-out directories: ab and cd, plus blobs itself is the root of the class.
	if got := w.class(clsBlobs).Dirs; got != 3 {
		t.Errorf("blob dirs = %d, want 3 (blobs, ab, cd)", got)
	}
	if got := w.class(clsBlobs).Apparent; got != 5100 {
		t.Errorf("blob apparent = %d, want 5100", got)
	}

	var sumFiles, sumDirs, sumApp, sumAlloc int64
	for _, c := range w.Classes {
		sumFiles += c.Files
		sumDirs += c.Dirs
		sumApp += c.Apparent
		sumAlloc += c.Allocated
	}
	if sumFiles != w.Total.Files || sumDirs != w.Total.Dirs || sumApp != w.Total.Apparent || sumAlloc != w.Total.Allocated {
		t.Errorf("classes do not sum to the total: files %d/%d dirs %d/%d apparent %d/%d allocated %d/%d",
			sumFiles, w.Total.Files, sumDirs, w.Total.Dirs, sumApp, w.Total.Apparent, sumAlloc, w.Total.Allocated)
	}
	if w.Total.Apparent >= 1<<20 {
		t.Error("the walk followed a symlink")
	}
	if runtime.GOOS != "windows" {
		if !w.AllocatedKnown {
			t.Fatal("allocated sizes should be known on unix")
		}
		// Every non-empty file takes at least one block on any file system
		// that is not compressing or inlining; allow inline-data file systems.
		for cls, c := range w.Classes {
			if c.Files > 0 && c.Allocated < 0 {
				t.Errorf("%s allocated = %d", cls, c.Allocated)
			}
		}
		if got := w.class(clsBlobs).Allocated; got < 5100 && got != 0 && w.class(clsBlobs).Dirs == 0 {
			t.Errorf("blob allocated %d below apparent", got)
		}
	}
}

func TestWalkDataDirEmptyAndMissing(t *testing.T) {
	w, err := walkDataDir(t.TempDir())
	if err != nil || w.Total.Files != 0 || w.Total.Dirs != 0 {
		t.Fatalf("empty dir: %+v, %v", w, err)
	}
	if _, err := walkDataDir(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing directory must be an error")
	}
}

func TestAccountFootprint(t *testing.T) {
	root := t.TempDir()
	writeSized(t, filepath.Join(root, "metadata", "users", "u1.db"), 100)
	writeSized(t, filepath.Join(root, "metadata", "users", "u1.db-wal"), 100)
	writeSized(t, filepath.Join(root, "metadata", "users", "u10.db"), 100)
	writeSized(t, filepath.Join(root, "search", "users", "u1", "a"), 10)
	writeSized(t, filepath.Join(root, "search", "users", "u1", "store", "b"), 10)
	writeSized(t, filepath.Join(root, "search", "users", "u10", "a"), 10)

	m, err := accountFootprint(root, "u1")
	if err != nil {
		t.Fatal(err)
	}
	// Two sqlite files and two bleve files, and the directories store and u1's
	// own entries (walkDataDir skips the root, so u1 itself is not counted).
	if m.Files != 4 || m.Dirs != 1 {
		t.Errorf("footprint = %+v, want 4 files and 1 directory (u10 must not match)", m)
	}
	none, err := accountFootprint(root, "absent")
	if err != nil || none.Inodes() != 0 {
		t.Errorf("absent account = %+v, %v", none, err)
	}
}
