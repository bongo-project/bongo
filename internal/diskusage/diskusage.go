// Package diskusage measures how much disk each storage component uses and
// keeps the last answer. The measurement walks directories, so it runs only in
// a background worker; the admin dashboard and /metrics read the cached
// snapshot and never walk anything themselves. The blob tree is never walked
// here: the blob store's incremental counters answer for it.
package diskusage

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

const (
	// FirstSampleDelay is how long after start the first sample is taken, so
	// startup is not competing with a directory walk.
	FirstSampleDelay = 30 * time.Second
	// SampleInterval is the time between samples.
	SampleInterval = 10 * time.Minute
)

// Snapshot is one immutable measurement. Every figure is bytes allocated on
// disk, and the components are disjoint: RaftLog lives inside the data Pebble
// and is subtracted from Pebble.
type Snapshot struct {
	SampledAt     time.Time
	Pebble        int64
	RaftLog       int64
	RaftSnapshots int64
	Blobs         int64
	// BlobsKnown is false until the blob counters are seeded; Blobs is then 0.
	BlobsKnown bool
	SQLite     int64
	Search     int64
	Spool      int64
	// RaftLogEntries is last index minus first index plus one, or 0.
	RaftLogEntries uint64
}

// Total is the sum of every known component.
func (s Snapshot) Total() int64 {
	return s.Pebble + s.RaftLog + s.RaftSnapshots + s.Blobs + s.SQLite + s.Search + s.Spool
}

// Sources are the places a sample reads from. A nil function or an empty
// directory means the node has no such component and it reads 0.
type Sources struct {
	// PebbleTotal is the whole data Pebble, raft log included.
	PebbleTotal func() int64
	// RaftLog estimates the share of PebbleTotal that holds the raft log.
	RaftLog func() int64
	// RaftEntries returns the number of raft log entries.
	RaftEntries func() (uint64, bool)
	// Blobs returns the blob store's incremental counters.
	Blobs func() (count int, bytes int64, known bool)

	SnapshotsDir string
	SQLiteDir    string
	SearchDir    string
	SpoolDir     string

	// Walk replaces every directory walk in tests.
	Walk func(ctx context.Context, dir string) (int64, error)
	// Publish receives every new snapshot (the metrics gauges).
	Publish func(Snapshot)
	Now     func() time.Time
}

// Sampler takes samples and serves the latest one.
type Sampler struct {
	src    Sources
	logger *slog.Logger
	last   atomic.Pointer[Snapshot]
}

// New returns a sampler. It has no snapshot until the first Sample.
func New(src Sources, logger *slog.Logger) *Sampler {
	if src.Now == nil {
		src.Now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Sampler{src: src, logger: logger}
}

// Latest returns the last snapshot; ok is false before the first sample.
// It reads an atomic pointer and does no I/O.
func (s *Sampler) Latest() (Snapshot, bool) {
	p := s.last.Load()
	if p == nil {
		return Snapshot{}, false
	}
	return *p, true
}

// Sample measures every component once and stores the result. A walk that
// fails keeps what it counted and logs a warning without file names.
func (s *Sampler) Sample(ctx context.Context) {
	var snap Snapshot
	if s.src.PebbleTotal != nil {
		snap.Pebble = s.src.PebbleTotal()
	}
	if s.src.RaftLog != nil {
		snap.RaftLog = s.src.RaftLog()
	}
	snap.RaftLog = max(snap.RaftLog, 0)
	snap.RaftLog = min(snap.RaftLog, max(snap.Pebble, 0))
	snap.Pebble = max(snap.Pebble-snap.RaftLog, 0)
	if s.src.RaftEntries != nil {
		snap.RaftLogEntries, _ = s.src.RaftEntries()
	}
	if s.src.Blobs != nil {
		_, snap.Blobs, snap.BlobsKnown = s.src.Blobs()
	}
	// A snapshot is a tarred copy of a Pebble checkpoint (state.bin), not a
	// link to Pebble's files, so a plain walk counts nothing twice.
	snap.RaftSnapshots = s.walk(ctx, "raft-snapshots", s.src.SnapshotsDir)
	snap.SQLite = s.walk(ctx, "metadata", s.src.SQLiteDir)
	snap.Search = s.walk(ctx, "search", s.src.SearchDir)
	snap.Spool = s.walk(ctx, "spool", s.src.SpoolDir)
	if ctx.Err() != nil {
		return
	}
	snap.SampledAt = s.src.Now()
	s.last.Store(&snap)
	if s.src.Publish != nil {
		s.src.Publish(snap)
	}
}

// walk sums the allocated bytes under dir, or uses the test walker when one
// is set.
func (s *Sampler) walk(ctx context.Context, name, dir string) int64 {
	if dir == "" {
		return 0
	}
	fn := WalkAllocated
	if s.src.Walk != nil {
		fn = s.src.Walk
	}
	n, err := fn(ctx, dir)
	if err != nil && ctx.Err() == nil {
		s.logger.Warn("disk-usage: walk failed", "dir", name, "error", err)
	}
	return n
}

// Run samples after FirstSampleDelay and then every SampleInterval until ctx
// ends. The delays are parameters so tests do not wait.
func (s *Sampler) Run(ctx context.Context, first, interval time.Duration) {
	timer := time.NewTimer(first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.Sample(ctx)
			timer.Reset(interval)
		}
	}
}

// WalkAllocated sums the allocated bytes of every regular file under dir. A
// missing directory counts 0; a file that vanishes during the walk is skipped.
// It stops when ctx ends.
func WalkAllocated(ctx context.Context, dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			total += allocated(info)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return total, err
}
