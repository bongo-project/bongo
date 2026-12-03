package diskusage

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func writeFile(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSampleClassifiesComponents(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "metadata", "system.db"), 64<<10)
	writeFile(t, filepath.Join(root, "metadata", "users", "ab", "u1.db-wal"), 64<<10)
	writeFile(t, filepath.Join(root, "search", "u1", "seg"), 128<<10)
	writeFile(t, filepath.Join(root, "raft-snapshots", "s1", "state.bin"), 32<<10)
	writeFile(t, filepath.Join(root, "spool", "m1"), 16<<10)

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var published atomic.Int32
	s := New(Sources{
		PebbleTotal:  func() int64 { return 1000 },
		RaftLog:      func() int64 { return 300 },
		RaftEntries:  func() (uint64, bool) { return 42, true },
		Blobs:        func() (int, int64, bool) { return 3, 5000, true },
		SnapshotsDir: filepath.Join(root, "raft-snapshots"),
		SQLiteDir:    filepath.Join(root, "metadata"),
		SearchDir:    filepath.Join(root, "search"),
		SpoolDir:     filepath.Join(root, "spool"),
		Now:          func() time.Time { return now },
		Publish:      func(Snapshot) { published.Add(1) },
	}, nil)

	if _, ok := s.Latest(); ok {
		t.Fatal("snapshot before the first sample")
	}
	s.Sample(context.Background())
	got, ok := s.Latest()
	if !ok {
		t.Fatal("no snapshot after Sample")
	}
	if published.Load() != 1 {
		t.Errorf("published %d times, want 1", published.Load())
	}
	if got.Pebble != 700 || got.RaftLog != 300 {
		t.Errorf("pebble/raft_log = %d/%d, want 700/300 (raft log subtracted from pebble)", got.Pebble, got.RaftLog)
	}
	if got.Blobs != 5000 || !got.BlobsKnown || got.RaftLogEntries != 42 || !got.SampledAt.Equal(now) {
		t.Errorf("blobs/entries/time wrong: %+v", got)
	}
	// Allocated bytes are at least the file size on every filesystem.
	for name, c := range map[string]struct{ got, min int64 }{
		"sqlite":         {got.SQLite, 128 << 10},
		"search":         {got.Search, 128 << 10},
		"raft_snapshots": {got.RaftSnapshots, 32 << 10},
		"spool":          {got.Spool, 16 << 10},
	} {
		if c.got < c.min {
			t.Errorf("%s = %d, want at least %d", name, c.got, c.min)
		}
	}
	if want := got.Pebble + got.RaftLog + got.RaftSnapshots + got.Blobs + got.SQLite + got.Search + got.Spool; got.Total() != want {
		t.Errorf("Total = %d, want %d", got.Total(), want)
	}
}

func TestSampleEdgeCases(t *testing.T) {
	tests := []struct {
		name      string
		pebble    int64
		raft      int64
		wantPeb   int64
		wantRaft  int64
		blobKnown bool
	}{
		{"raft estimate above pebble total is capped", 100, 500, 0, 100, false},
		{"negative raft estimate is floored", 100, -5, 100, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := New(Sources{
				PebbleTotal: func() int64 { return tt.pebble },
				RaftLog:     func() int64 { return tt.raft },
				Blobs:       func() (int, int64, bool) { return 0, 0, tt.blobKnown },
			}, nil)
			s.Sample(context.Background())
			got, _ := s.Latest()
			if got.Pebble != tt.wantPeb || got.RaftLog != tt.wantRaft || got.BlobsKnown != tt.blobKnown {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestWalkMissingDirIsZeroAndCancellable(t *testing.T) {
	n, err := WalkAllocated(context.Background(), filepath.Join(t.TempDir(), "nope"))
	if err != nil || n != 0 {
		t.Fatalf("missing dir = %d, %v; want 0, nil", n, err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), 10)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := WalkAllocated(ctx, dir); err == nil {
		t.Error("cancelled walk returned no error")
	}
}

// TestLatestDoesNotWalk: reading the snapshot, as a dashboard request or a
// scrape does, never calls the walker.
func TestLatestDoesNotWalk(t *testing.T) {
	var walks atomic.Int32
	s := New(Sources{
		SQLiteDir: "x",
		SearchDir: "y",
		Walk: func(context.Context, string) (int64, error) {
			walks.Add(1)
			return 1, nil
		},
	}, nil)
	s.Sample(context.Background())
	after := walks.Load()
	if after != 2 {
		t.Fatalf("sample walked %d times, want 2", after)
	}
	for range 5 {
		s.Latest()
	}
	if walks.Load() != after {
		t.Errorf("Latest walked: %d -> %d", after, walks.Load())
	}
}

func TestRunSamplesAndStops(t *testing.T) {
	var published atomic.Int32
	s := New(Sources{Publish: func(Snapshot) { published.Add(1) }}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx, time.Millisecond, time.Millisecond); close(done) }()
	deadline := time.After(5 * time.Second)
	for published.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("Run did not sample twice")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}
