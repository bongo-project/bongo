package store

import (
	"testing"

	"github.com/blevesearch/bleve/v2"

	"github.com/bongo-project/bongo/internal/observability"
)

// TestIndexCommitCounters pins that each indexed message counts one SQLite
// commit and one Bleve Index call, and that doing nothing counts none.
func TestIndexCommitCounters(t *testing.T) {
	mm, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mm.Close() })
	sm := newTestSearchManager(t)

	tests := []struct {
		name       string
		messages   int
		wantSQLite uint64
		wantBleve  uint64
	}{
		{"none", 0, 0, 0},
		{"one message", 1, 1, 1},
		{"three messages", 3, 3, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s0, b0 := observability.IndexSQLiteCommits(), observability.IndexBleveBatches()
			for i := range tc.messages {
				guid := tc.name + "-" + string(rune('a'+i))
				if err := mm.IndexMail("user1", guid, "Subject", "a@example.com", 1700000000, 10); err != nil {
					t.Fatalf("IndexMail: %v", err)
				}
				if err := sm.IndexMail("user1", guid, "Subject", "a@example.com", nil, "", 1700000000, false, nil); err != nil {
					t.Fatalf("search IndexMail: %v", err)
				}
			}
			if got := observability.IndexSQLiteCommits() - s0; got != tc.wantSQLite {
				t.Errorf("sqlite commits = %d, want %d", got, tc.wantSQLite)
			}
			if got := observability.IndexBleveBatches() - b0; got != tc.wantBleve {
				t.Errorf("bleve batches = %d, want %d", got, tc.wantBleve)
			}
		})
	}
}

// TestIndexBleveCountOnlyOnSuccess: an Index call that fails is not counted,
// as a SQLite transaction that fails to commit is not.
func TestIndexBleveCountOnlyOnSuccess(t *testing.T) {
	idx, err := bleve.NewMemOnly(bleve.NewIndexMapping())
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	b0 := observability.IndexBleveBatches()
	if err := (&BorrowedMailIndex{idx: idx}).IndexMail("g1", "Subject", "a@example.com", nil, "", 1700000000, false, nil); err == nil {
		t.Fatal("IndexMail on a closed index succeeded")
	}
	if got := observability.IndexBleveBatches() - b0; got != 0 {
		t.Errorf("a failed Index call counted %d", got)
	}
}
