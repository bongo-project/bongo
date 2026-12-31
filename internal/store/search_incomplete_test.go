package store

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLostQueuedMailMarksIncomplete covers the delayed writes nobody gets an
// error from: the timer's, the one before a read, and the one at Close.
func TestLostQueuedMailMarksIncomplete(t *testing.T) {
	for name, flush := range map[string]func(*SearchManager){
		"timer":      func(sm *SearchManager) { sm.flushQueuedMail() },
		"before use": func(sm *SearchManager) { sm.flushBeforeUse("u1") },
		"close":      func(sm *SearchManager) { _ = sm.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			// Not newTestSearchManager: it closes the manager again at cleanup.
			sm, err := NewSearchManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			// A file where the user's index directory belongs.
			dir := sm.indexDir("u1")
			if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := sm.QueueMail("u1", []MailIndexDoc{{GUID: "m1", Subject: "s"}}); err != nil {
				t.Fatal(err)
			}
			if sm.Incomplete() {
				t.Fatal("incomplete before the write")
			}
			flush(sm)
			if name != "close" {
				defer func() { _ = sm.Close() }()
			}
			if !sm.Incomplete() {
				t.Error("a lost write was not recorded")
			}
		})
	}
}
