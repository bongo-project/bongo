package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/raft"

	"github.com/bongo-project/bongo/internal/cluster"
)

func TestRaftRecorderAndReplay(t *testing.T) {
	dir := t.TempDir()
	sidecar := filepath.Join(dir, "raft.sidecar")
	rec, err := newRaftRecorder(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	// Concurrent recorders, as the loader's shards are.
	var wg sync.WaitGroup
	const workers, each = 4, 300
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				rec.record([]byte(fmt.Sprintf("command %d-%d %s", w, i, strings.Repeat("x", 40))))
			}
		}()
	}
	wg.Wait()
	if err := rec.close(); err != nil {
		t.Fatal(err)
	}
	if rec.entries != workers*each {
		t.Fatalf("recorded %d entries, want %d", rec.entries, workers*each)
	}

	rep, err := replayRaftLog(sidecar, filepath.Join(dir, "log"), 100)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Entries != rec.entries || rep.PayloadBytes != rec.bytes {
		t.Errorf("replayed %d entries and %d bytes, recorded %d and %d", rep.Entries, rep.PayloadBytes, rec.entries, rec.bytes)
	}
	if rep.OnDisk.Allocated <= 0 || rep.Compacted.Allocated <= 0 {
		t.Errorf("no size measured: %+v", rep)
	}
	if rep.EntriesPerMessage == nil || *rep.EntriesPerMessage != float64(rec.entries)/100 {
		t.Errorf("entries per message = %v", rep.EntriesPerMessage)
	}

	// The entries are in the server's own log store, in order, from index 1.
	ps, err := openQuietPebble(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	rs := cluster.NewRaftStore(ps)
	if first, _ := rs.FirstIndex(); first != 1 {
		t.Errorf("first index = %d", first)
	}
	if last, _ := rs.LastIndex(); last != uint64(rec.entries) {
		t.Errorf("last index = %d, want %d", last, rec.entries)
	}
	var l raft.Log
	if err := rs.GetLog(uint64(rec.entries), &l); err != nil || l.Type != raft.LogCommand || len(l.Data) == 0 {
		t.Errorf("last log = %+v, %v", l, err)
	}
}

func TestReplayRefusesDamagedSidecar(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"oversized entry", binary.AppendUvarint(nil, maxRaftPayload+1), "over the"},
		{"truncated payload", append(binary.AppendUvarint(nil, 50), []byte("short")...), "read raft sidecar"},
		{"bad length", []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, "read raft sidecar"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("s%d", i))
			if err := os.WriteFile(path, tt.data, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := replayRaftLog(path, filepath.Join(dir, fmt.Sprintf("log%d", i)), 1)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	if _, err := newRaftRecorder(filepath.Join(dir, "s0")); err == nil {
		t.Error("an existing sidecar must not be overwritten")
	}
}
