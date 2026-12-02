package imap

import (
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/bongo-project/bongo/internal/store"
)

// TestSearchBleveTextPhrase pins that an IMAP SEARCH TEXT holding a quoted
// phrase still finds the message with those words and not one lacking a word,
// through the real search index (which keeps no term vectors).
func TestSearchBleveTextPhrase(t *testing.T) {
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	for guid, body := range map[string]string{
		"hit":  "the quick brown fox",
		"miss": "the quick red fox",
	} {
		if err := sm.IndexMail("u1", guid, "Subject", "a@example.test", nil, body, 1, false, nil); err != nil {
			t.Fatal(err)
		}
	}

	got, err := searchBleve(sm, "u1", &imap.SearchCriteria{Text: []string{`"quick brown"`}})
	if err != nil {
		t.Fatalf("searchBleve: %v", err)
	}
	if _, ok := got["hit"]; !ok || len(got) != 1 {
		t.Errorf("TEXT phrase matched %v, want only hit", got)
	}
}
