package store

import (
	"fmt"
	"strings"
	"testing"

	zapx "github.com/blevesearch/zapx/v16"
)

// TestSegmentBufferBumpIsOff pins the zapx setting: with the default bump of
// 100, every one-message segment the live indexer writes reserves about 101
// times its size in memory.
func TestSegmentBufferBumpIsOff(t *testing.T) {
	if got := zapx.NewSegmentBufferNumResultsBump; got != 0 {
		t.Fatalf("zapx.NewSegmentBufferNumResultsBump = %d, want 0", got)
	}
}

func borrowedDocCount(t *testing.T, b *BorrowedMailIndex) uint64 {
	t.Helper()
	n, err := b.idx.DocCount()
	if err != nil {
		t.Fatalf("DocCount: %v", err)
	}
	return n
}

func TestQueueMailWritesInBatches(t *testing.T) {
	tests := []struct {
		name      string
		docs      int
		body      string
		wantAuto  uint64 // written before Flush
		wantTotal uint64
	}{
		{"under both limits", 3, "short", 0, 3},
		{"document limit", DefaultBatchDocs + 3, "short", DefaultBatchDocs, DefaultBatchDocs + 3},
		{"byte limit", 3, strings.Repeat("word ", borrowedBatchBytes/5+1), 3, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sm, err := NewSearchManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer sm.Close()
			b, release, err := sm.BorrowMail("u1")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			for i := range tc.docs {
				if err := b.QueueMail(fmt.Sprintf("g%04d", i), "subject", "a@example.com", nil, tc.body, 1700000000, false, nil); err != nil {
					t.Fatalf("QueueMail %d: %v", i, err)
				}
			}
			if got := borrowedDocCount(t, b); got != tc.wantAuto {
				t.Errorf("before Flush: %d documents written, want %d", got, tc.wantAuto)
			}
			if err := b.Flush(); err != nil {
				t.Fatalf("Flush: %v", err)
			}
			if got := borrowedDocCount(t, b); got != tc.wantTotal {
				t.Errorf("after Flush: %d documents, want %d", got, tc.wantTotal)
			}
			if b.Pending() != 0 {
				t.Errorf("Pending after Flush = %d, want 0", b.Pending())
			}
		})
	}
}
