package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newSearch(t *testing.T) *store.SearchManager {
	t.Helper()
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	return sm
}

// failingQueue is a search manager whose live batch writes fail.
type failingQueue struct{ *store.SearchManager }

func (failingQueue) QueueMail(string, []store.MailIndexDoc) error {
	return errors.New("no space left on device")
}

// A live write that fails loses the documents, so the clean-shutdown marker
// must not vouch for the indexes.
func TestFailedLiveIndexWriteLeavesIndexesIncomplete(t *testing.T) {
	env := newFSMTestEnv(t)
	env.fsm.SetSearchManager(failingQueue{newSearch(t)})
	if !env.fsm.DerivedIndexesComplete() {
		t.Fatal("incomplete before any write")
	}
	val, _ := proto.Marshal(&bongov1.MailMeta{Guid: "m1", Subject: "findme"})
	env.fsm.flushLiveBatch(failingQueue{}.QueueMail, func() *liveMailBatch {
		b := &liveMailBatch{}
		env.fsm.runDerivedIndexesInto(&bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: []byte("/user/u1/mail/m1"), Value: val}, b)
		return b
	}())
	if env.fsm.DerivedIndexesComplete() {
		t.Error("DerivedIndexesComplete = true after a failed live write")
	}
}

// The search manager's own delayed write has no caller to return an error to.
func TestSearchManagerReportsLostWrites(t *testing.T) {
	env := newFSMTestEnv(t)
	sm := newSearch(t)
	env.fsm.SetSearchManager(sm)
	sm.MarkIncomplete()
	if env.fsm.DerivedIndexesComplete() {
		t.Error("DerivedIndexesComplete = true although the search manager lost a write")
	}
}

// A catch-up whose full batches fail part way is failed, not caught up.
func TestCatchUpWithFailedBatchFails(t *testing.T) {
	env := newFSMTestEnv(t)
	sm := newSearch(t)
	env.fsm.SetSearchManager(sm)
	putProfile(t, env, 1, "u1")
	val, _ := proto.Marshal(&bongov1.MailMeta{Guid: "m1", Subject: "findme"})
	if err := env.pebble.Set([]byte("/user/u1/mail/m1"), val); err != nil {
		t.Fatal(err)
	}
	// An indexer without BorrowMail is written per message, through the same
	// error path as a full batch.
	env.fsm.SetSearchManager(failingIndexer{sm})
	env.fsm.indexInflight.Add(1)
	env.fsm.catchup.mark("u1", time.Now())
	env.fsm.catchupOne()
	if env.fsm.DerivedIndexesComplete() {
		t.Error("DerivedIndexesComplete = true after a catch-up lost a write")
	}
}

// failingIndexer implements only SearchIndexer.
type failingIndexer struct{ SearchIndexer }

func (failingIndexer) IndexMail(string, string, string, string, []string, string, int64, bool, []string, ...float64) error {
	return errors.New("no space left on device")
}

// A start-up rebuild that could not write a user's index goes on with the
// others, and the run leaves no marker behind.
func TestRebuildThatLosesAUserIsIncomplete(t *testing.T) {
	env := newFSMTestEnv(t)
	dir := t.TempDir()
	sm, err := store.NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	env.fsm.SetSearchManager(sm)
	for _, u := range []string{"u1", "u2"} {
		val, _ := proto.Marshal(&bongov1.MailMeta{Guid: "m1", Subject: "findme"})
		if err := env.pebble.Set([]byte("/user/"+u+"/mail/m1"), val); err != nil {
			t.Fatal(err)
		}
	}
	// A file where u1's index directory belongs.
	bad := filepath.Join(dir, "search", "users", store.UserBucket("u1"), "u1")
	if err := os.MkdirAll(filepath.Dir(bad), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rebuildDerivedIndexes(env.pebble, env.blobs, env.metadata, sm, env.fsm.logger); err != nil {
		t.Fatal(err)
	}
	if got := searchGUIDs(t, sm, "u2"); len(got) != 1 {
		t.Errorf("u2 not rebuilt: %v", got)
	}
	if env.fsm.DerivedIndexesComplete() {
		t.Error("DerivedIndexesComplete = true after a rebuild that lost a user")
	}
}
