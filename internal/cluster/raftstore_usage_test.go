package cluster

import (
	"testing"

	"github.com/hashicorp/raft"
)

func TestEntryCount(t *testing.T) {
	tests := []struct {
		name   string
		store  []uint64
		delete [2]uint64
		want   uint64
	}{
		{"empty", nil, [2]uint64{}, 0},
		{"one to ten", []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, [2]uint64{}, 10},
		{"head trimmed after a snapshot", []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, [2]uint64{1, 6}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs := newTestRaftStore(t)
			for _, i := range tt.store {
				if err := rs.StoreLog(&raft.Log{Index: i, Term: 1, Data: []byte("d")}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.delete[1] != 0 {
				if err := rs.DeleteRange(tt.delete[0], tt.delete[1]); err != nil {
					t.Fatal(err)
				}
			}
			got, err := rs.EntryCount()
			if err != nil || got != tt.want {
				t.Fatalf("EntryCount = %d, %v; want %d", got, err, tt.want)
			}
		})
	}
}

// TestEstimateDiskUsageCoversOnlyTheLog: stable-store keys sit beside the log
// in the same Pebble and must not be counted as log.
func TestEstimateDiskUsageCoversOnlyTheLog(t *testing.T) {
	rs := newTestRaftStore(t)
	if got := rs.EstimateDiskUsage(); got < 0 {
		t.Fatalf("estimate = %d", got)
	}
	if err := rs.Set([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if got := rs.EstimateDiskUsage(); got != 0 {
		t.Errorf("estimate with no log entries = %d, want 0", got)
	}
}
