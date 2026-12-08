package store

import (
	"fmt"
	"os"
	"testing"
	"time"
)

const queueTestUser = "6a78b77e-389e-40c3-aa41-a76bb6016fe7"

func setMailQueueDelay(t *testing.T, d time.Duration) {
	t.Helper()
	old := MailQueueDelay
	MailQueueDelay = d
	t.Cleanup(func() { MailQueueDelay = old })
}

func queueTestDoc(guid string) MailIndexDoc {
	return MailIndexDoc{GUID: guid, Subject: "queued " + guid, From: "a@example.test", Body: "plover " + guid, ReceivedAt: 1}
}

// rawDocCount reads the user's index without flushing the queue first.
func rawDocCount(t *testing.T, sm *SearchManager, userID string) uint64 {
	t.Helper()
	idx, release, err := sm.acquireRead(userID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if idx == nil {
		return 0
	}
	n, err := idx.DocCount()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func newQueueTestManager(t *testing.T) (*SearchManager, string) {
	t.Helper()
	dir := t.TempDir()
	sm, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	return sm, dir
}

// TestQueueMailHoldsThenWritesOnce checks that mail queued one message at a
// time is not written at once but together after MailQueueDelay. One batch per
// message made Scorch write and merge a segment per message.
func TestQueueMailHoldsThenWritesOnce(t *testing.T) {
	setMailQueueDelay(t, 300*time.Millisecond)
	sm, _ := newQueueTestManager(t)
	for _, g := range []string{"a", "b", "c"} {
		if err := sm.QueueMail(queueTestUser, []MailIndexDoc{queueTestDoc(g)}); err != nil {
			t.Fatal(err)
		}
	}
	if n := rawDocCount(t, sm, queueTestUser); n != 0 {
		t.Fatalf("documents written before MailQueueDelay: %d", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for rawDocCount(t, sm, queueTestUser) != 3 {
		if time.Now().After(deadline) {
			t.Fatalf("queued documents never written: %d of 3", rawDocCount(t, sm, queueTestUser))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestQueueMailSearchSeesQueued checks that a search flushes the user's queue
// first, so an IMAP SEARCH straight after delivery finds the message.
func TestQueueMailSearchSeesQueued(t *testing.T) {
	setMailQueueDelay(t, time.Hour)
	sm, _ := newQueueTestManager(t)
	if err := sm.QueueMail(queueTestUser, []MailIndexDoc{queueTestDoc("a")}); err != nil {
		t.Fatal(err)
	}
	hits, err := sm.Search(queueTestUser, "plover", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].GUID != "a" {
		t.Fatalf("Search = %+v, want the queued message", hits)
	}
}

// TestQueueMailDeleteNotOvertaken checks that a delete of a queued message
// writes the queue first, so the document does not come back after it.
func TestQueueMailDeleteNotOvertaken(t *testing.T) {
	setMailQueueDelay(t, 50*time.Millisecond)
	sm, _ := newQueueTestManager(t)
	for _, g := range []string{"a", "b"} {
		if err := sm.QueueMail(queueTestUser, []MailIndexDoc{queueTestDoc(g)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sm.DeleteMailIndex(queueTestUser, "a"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // past the timer
	if n := rawDocCount(t, sm, queueTestUser); n != 1 {
		t.Fatalf("doc count = %d, want 1 (b only)", n)
	}
}

// TestQueueMailCloseWrites checks that Close writes what is queued: the
// entries are committed in Raft and shutdown then marks the indexes clean.
func TestQueueMailCloseWrites(t *testing.T) {
	setMailQueueDelay(t, time.Hour)
	dir := t.TempDir()
	sm, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.QueueMail(queueTestUser, []MailIndexDoc{queueTestDoc("a")}); err != nil {
		t.Fatal(err)
	}
	if err := sm.Close(); err != nil {
		t.Fatal(err)
	}
	sm2, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm2.Close() })
	if n := rawDocCount(t, sm2, queueTestUser); n != 1 {
		t.Fatalf("doc count after reopen = %d, want 1", n)
	}
}

// TestQueueMailFullWritesAtOnce checks that a user's queue is written as soon
// as it reaches DefaultBatchDocs, so one batch never grows without limit.
func TestQueueMailFullWritesAtOnce(t *testing.T) {
	setMailQueueDelay(t, time.Hour)
	sm, _ := newQueueTestManager(t)
	docs := make([]MailIndexDoc, DefaultBatchDocs)
	for i := range docs {
		docs[i] = queueTestDoc(fmt.Sprintf("m%d", i))
	}
	if err := sm.QueueMail(queueTestUser, docs); err != nil {
		t.Fatal(err)
	}
	if n := rawDocCount(t, sm, queueTestUser); n != uint64(DefaultBatchDocs) {
		t.Fatalf("doc count = %d, want %d written at once", n, DefaultBatchDocs)
	}
}

// TestQueueMailDeleteUserDrops checks that deleting a user discards their
// queued documents, so the timer does not recreate the removed index.
func TestQueueMailDeleteUserDrops(t *testing.T) {
	setMailQueueDelay(t, 50*time.Millisecond)
	sm, _ := newQueueTestManager(t)
	if err := sm.QueueMail(queueTestUser, []MailIndexDoc{queueTestDoc("a")}); err != nil {
		t.Fatal(err)
	}
	if err := sm.DeleteUser(queueTestUser); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // past the timer
	if _, err := os.Stat(sm.indexDir(queueTestUser)); !os.IsNotExist(err) {
		t.Fatalf("index directory after DeleteUser and the timer: %v, want it absent", err)
	}
}
