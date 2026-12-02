package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"github.com/bongo-project/bongo/internal/cluster"
)

// The bulk loader applies every command at Raft index 0, so it writes no Raft
// log, and a walk of its data directory would truthfully show none. A server
// writes one log entry per command, in the same Pebble database (key prefix
// "_raft/log/"). To measure that cost the loader's commands are recorded to a
// sidecar file, outside the measured directory, and replayed into a scratch
// Pebble store through the server's own Raft log store.

// maxRaftPayload bounds one replayed entry, so a damaged sidecar cannot make
// the tool allocate without limit. No command the loader applies is near it.
const maxRaftPayload = 64 << 20

// raftRecorder appends each command, length-prefixed, to a sidecar file.
type raftRecorder struct {
	mu      sync.Mutex
	f       *os.File
	w       *bufio.Writer
	entries int64
	bytes   int64
	err     error
}

func newRaftRecorder(path string) (*raftRecorder, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a path in the tool's own work directory
	if err != nil {
		return nil, fmt.Errorf("create raft sidecar: %w", err)
	}
	return &raftRecorder{f: f, w: bufio.NewWriterSize(f, 1<<20)}, nil
}

// record is safe for concurrent use. A write error is kept and returned by
// close, so a full disk is reported rather than silently shortening the log.
func (r *raftRecorder) record(data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return
	}
	var lenBuf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lenBuf[:], uint64(len(data)))
	if _, err := r.w.Write(lenBuf[:n]); err != nil {
		r.err = err
		return
	}
	if _, err := r.w.Write(data); err != nil {
		r.err = err
		return
	}
	r.entries++
	r.bytes += int64(len(data))
}

func (r *raftRecorder) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := errors.Join(r.err, r.w.Flush(), r.f.Close())
	if err != nil {
		return fmt.Errorf("raft sidecar: %w", err)
	}
	return nil
}

// raftReport is the Raft log cost of one shape.
type raftReport struct {
	Entries      int64 `json:"entries"`
	PayloadBytes int64 `json:"payload_bytes"`
	// OnDisk is the scratch store's size as left after the replay (the WAL and
	// level 0 tables a server would also have right after writing); Compacted
	// after a flush and a full compaction.
	OnDisk    measure `json:"on_disk_as_left"`
	Compacted measure `json:"on_disk_compacted"`

	EntriesPerMessage        *float64 `json:"entries_per_message"`
	PayloadBytesPerMessage   *float64 `json:"payload_bytes_per_message"`
	OnDiskBytesPerMessage    *float64 `json:"on_disk_bytes_per_message"`
	CompactedBytesPerMessage *float64 `json:"compacted_bytes_per_message"`
}

// replayRaftLog writes the recorded commands as log entries 1..n into a fresh
// Pebble store under scratchDir and measures its directory.
func replayRaftLog(sidecar, scratchDir string, messages int64) (*raftReport, error) {
	f, err := os.Open(sidecar) // #nosec G304 -- a path in the tool's own work directory
	if err != nil {
		return nil, fmt.Errorf("open raft sidecar: %w", err)
	}
	defer f.Close()
	ps, err := openQuietPebble(scratchDir)
	if err != nil {
		return nil, fmt.Errorf("open scratch store: %w", err)
	}
	rs := cluster.NewRaftStore(ps)
	rep := &raftReport{}
	rd := bufio.NewReaderSize(f, 1<<20)
	const batch = 512
	var logs []*raft.Log
	flush := func() error {
		if len(logs) == 0 {
			return nil
		}
		err := rs.StoreLogs(logs)
		logs = logs[:0]
		return err
	}
	var replayErr error
	var index uint64
	for {
		index++
		n, err := binary.ReadUvarint(rd)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			replayErr = fmt.Errorf("read raft sidecar: %w", err)
			break
		}
		if n > maxRaftPayload {
			replayErr = fmt.Errorf("raft sidecar: an entry of %d bytes is over the %d byte bound", n, maxRaftPayload)
			break
		}
		data := make([]byte, n)
		if _, err := io.ReadFull(rd, data); err != nil {
			replayErr = fmt.Errorf("read raft sidecar: %w", err)
			break
		}
		rep.Entries++
		rep.PayloadBytes += int64(len(data))
		logs = append(logs, &raft.Log{
			Index: index, Term: 1, Type: raft.LogCommand, Data: data, AppendedAt: time.Now(),
		})
		if len(logs) == batch {
			if replayErr = flush(); replayErr != nil {
				break
			}
		}
	}
	if replayErr == nil {
		replayErr = flush()
	}
	if err := errors.Join(replayErr, ps.Close()); err != nil {
		return nil, fmt.Errorf("replay raft log: %w", err)
	}
	w, err := walkDataDir(scratchDir)
	if err != nil {
		return nil, err
	}
	rep.OnDisk = w.Total
	if err := compactPebbleDir(scratchDir); err != nil {
		return nil, err
	}
	w, err = walkDataDir(scratchDir)
	if err != nil {
		return nil, err
	}
	rep.Compacted = w.Total
	rep.EntriesPerMessage = perItem(rep.Entries, messages)
	rep.PayloadBytesPerMessage = perItem(rep.PayloadBytes, messages)
	rep.OnDiskBytesPerMessage = perItem(rep.OnDisk.Allocated, messages)
	rep.CompactedBytesPerMessage = perItem(rep.Compacted.Allocated, messages)
	return rep, nil
}

// compactPebbleDir reopens a Pebble directory, flushes the memtable and
// compacts the whole key range, then closes it. What is left is the size the
// data settles at once compaction has caught up.
func compactPebbleDir(dir string) error {
	ps, err := openQuietPebble(dir)
	if err != nil {
		return fmt.Errorf("reopen %s for compaction: %w", filepath.Base(dir), err)
	}
	db := ps.DB()
	cerr := db.Flush()
	if cerr == nil {
		cerr = db.Compact([]byte{0x00}, []byte{0xFF, 0xFF}, true)
	}
	if err := errors.Join(cerr, ps.Close()); err != nil {
		return fmt.Errorf("compact %s: %w", filepath.Base(dir), err)
	}
	return nil
}
