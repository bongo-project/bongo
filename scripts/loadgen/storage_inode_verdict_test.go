package main

import (
	"path/filepath"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
)

func TestInodeVerdict(t *testing.T) {
	tests := []struct {
		name         string
		allocated    int64
		inodes       int64
		wantPerInode float64
		wantFirst    bool
		wantNil      bool
	}{
		{"bytes run out first", 100 << 20, 1000, float64(100<<20) / 1000, false, false},
		{"inodes run out first", 1 << 20, 1000, float64(1<<20) / 1000, true, false},
		{"exactly at the ratio", ext4DefaultInodeRatio * 10, 10, ext4DefaultInodeRatio, false, false},
		{"no inodes", 100, 0, 0, false, true},
		{"no bytes", 0, 100, 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			per, first := inodeVerdict(tt.allocated, tt.inodes)
			if tt.wantNil {
				if per != nil || first != nil {
					t.Fatalf("got %v %v, want nil", per, first)
				}
				return
			}
			if per == nil || first == nil {
				t.Fatal("nil result")
			}
			if *per != tt.wantPerInode || *first != tt.wantFirst {
				t.Fatalf("per inode %v first %v, want %v %v", *per, *first, tt.wantPerInode, tt.wantFirst)
			}
		})
	}
}

// deriveFigures carries the verdict: a shape whose files are all tiny runs out
// of inodes first on a default ext4, one with large files does not.
func TestDeriveFiguresInodeVerdict(t *testing.T) {
	base := &walkResult{Classes: map[string]*measure{}}
	small := &walkResult{Classes: map[string]*measure{}, Total: measure{Files: 5000, Dirs: 100, Allocated: 5100 * 4096}}
	large := &walkResult{Classes: map[string]*measure{}, Total: measure{Files: 10, Dirs: 1, Allocated: 500 << 20}}
	fs := deriveFigures(small, base, 10, 100, 1000, nil, nil)
	if fs.InodesRunOutFirst == nil || !*fs.InodesRunOutFirst {
		t.Errorf("4 KiB per inode must run out of inodes first, got %v", fs.InodesRunOutFirst)
	}
	fl := deriveFigures(large, base, 10, 100, 1000, nil, nil)
	if fl.InodesRunOutFirst == nil || *fl.InodesRunOutFirst {
		t.Errorf("large files must run out of bytes first, got %v", fl.InodesRunOutFirst)
	}
}

func TestAccountFootprintFollowsBuckets(t *testing.T) {
	root := t.TempDir()
	b := store.UserBucket("u1")
	writeSized(t, filepath.Join(root, "metadata", "users", b, "u1.db"), 100)
	writeSized(t, filepath.Join(root, "metadata", "users", b, "u1.db-wal"), 100)
	writeSized(t, filepath.Join(root, "metadata", "users", b, "u10.db"), 100)
	writeSized(t, filepath.Join(root, "search", "users", b, "u1", "a"), 10)
	writeSized(t, filepath.Join(root, "search", "users", b, "u1", "store", "b"), 10)
	writeSized(t, filepath.Join(root, "search", "users", b, "u10", "a"), 10)
	m, err := accountFootprint(root, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Files != 4 || m.Dirs != 1 {
		t.Errorf("bucketed footprint = %+v, want 4 files and 1 directory (u10 must not match, the shared bucket is not the account's)", m)
	}
}
