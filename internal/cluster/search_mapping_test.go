package cluster

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// staleMappingEnv builds an environment whose search directory holds a user
// index from before the current mapping (no version file), seeds Pebble with
// one mail, one contact and one event, and writes a clean-shutdown marker at
// the applied index, so only the stale mapping can force a rebuild.
func staleMappingEnv(t *testing.T) (*fsmTestEnv, *store.SearchManager) {
	t.Helper()
	env := newFSMTestEnv(t)
	sm, err := store.NewSearchManager(env.dir)
	if err != nil {
		t.Fatal(err)
	}

	hash, err := env.blobs.Put([]byte(rawTestMessage))
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string, m proto.Message) {
		t.Helper()
		v, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.pebble.Set([]byte(key), v); err != nil {
			t.Fatal(err)
		}
	}
	put("/user/u1/mail/m1", &bongov1.MailMeta{
		Guid: "m1", Subject: "Hello", From: "sender@example.com", To: []string{"u1@example.com"},
		ReceivedAt: 1700000000, RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(rawTestMessage))},
	})
	put("/user/u1/contact/c1", &bongov1.Contact{Guid: "c1", DisplayName: "Alice Example", Email: "alice@example.test"})
	put("/user/u1/event/e1", &bongov1.Event{Guid: "e1", Title: "Planning meeting"})

	// Something in the old index that the rebuild must not resurrect.
	if err := sm.IndexMail("u1", "ghost", "Ghost", "x@example.com", nil, "zanzibar", 1, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := sm.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(env.dir, "search", store.MailIndexMappingVersionFile)); err != nil {
		t.Fatal(err)
	}
	sm, err = store.NewSearchManager(env.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	if !sm.MappingStale() {
		t.Fatal("setup: mapping should be stale")
	}
	if err := WriteDerivedIndexMarker(env.dir, AppliedIndex(env.pebble)); err != nil {
		t.Fatal(err)
	}
	return env, sm
}

func TestStaleMappingForcesRebuildDespiteCleanMarker(t *testing.T) {
	env, sm := staleMappingEnv(t)

	if err := checkDerivedIndexes(env.dir, env.pebble, env.blobs, env.metadata, sm, testLogger(), false); err != nil {
		t.Fatalf("checkDerivedIndexes: %v", err)
	}

	if sm.MappingStale() {
		t.Error("mapping still stale after a successful rebuild")
	}
	if hits, err := sm.Search("u1", "pumpernickel", 10); err != nil || len(hits) != 1 {
		t.Errorf("body search = %d hits, err %v; want 1", len(hits), err)
	}
	if hits, _ := sm.Search("u1", "zanzibar", 10); len(hits) != 0 {
		t.Errorf("a document from the old index survived the reset: %v", hits)
	}
	if cs, err := sm.SearchContacts("u1", "alice", 10); err != nil || len(cs) != 1 || cs[0].DisplayName != "Alice Example" {
		t.Errorf("contact search = %+v, err %v; want the rebuilt contact", cs, err)
	}
	if es, err := sm.SearchEvents("u1", "planning", 10); err != nil || len(es) != 1 || es[0].Title != "Planning meeting" {
		t.Errorf("event search = %+v, err %v; want the rebuilt event", es, err)
	}

	// A second start finds the mapping current and the marker honoured.
	if err := WriteDerivedIndexMarker(env.dir, AppliedIndex(env.pebble)); err != nil {
		t.Fatal(err)
	}
	logs := &syncLogBuffer{}
	if err := checkDerivedIndexes(env.dir, env.pebble, env.blobs, env.metadata, sm, slog.New(slog.NewTextHandler(logs, nil)), false); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); !strings.Contains(got, "skipping rebuild") {
		t.Errorf("a current mapping with a clean marker must skip the rebuild; logs:\n%s", got)
	}
}

// failingMarkSearch is a search manager whose version write fails.
type failingMarkSearch struct{ *store.SearchManager }

func (failingMarkSearch) MarkMappingCurrent() error { return errors.New("disk full") }

func TestFailedRebuildLeavesMappingStale(t *testing.T) {
	env, sm := staleMappingEnv(t)

	err := checkDerivedIndexes(env.dir, env.pebble, env.blobs, env.metadata, failingMarkSearch{sm}, testLogger(), false)
	if err == nil {
		t.Fatal("want the failed version write reported")
	}
	if !sm.MappingStale() {
		t.Error("mapping marked current although the rebuild did not finish")
	}
}

func TestStaleMappingOnRestoreStartResetsAndLeavesRebuildToRestore(t *testing.T) {
	env, sm := staleMappingEnv(t)

	if err := checkDerivedIndexes(env.dir, env.pebble, env.blobs, env.metadata, sm, testLogger(), true); err != nil {
		t.Fatal(err)
	}
	if hits, _ := sm.Search("u1", "zanzibar", 10); len(hits) != 0 {
		t.Errorf("old index still answers on the restore path: %v", hits)
	}
	if !sm.MappingStale() {
		t.Error("restore path must leave marking to the rebuild FSM.Restore runs")
	}
	// The restore's own rebuild marks it.
	if err := rebuildDerivedIndexes(env.pebble, env.blobs, env.metadata, sm, testLogger()); err != nil {
		t.Fatal(err)
	}
	if sm.MappingStale() {
		t.Error("mapping still stale after the restore's rebuild")
	}
}

// BenchmarkRebuildDerivedIndexes measures the start-up rebuild that follows a
// mapping change: reset the per-user Bleve indexes, then re-index every
// message (blob read, MIME parse, SQLite and Bleve). It reports messages per
// second; each message holds 20 KiB of words.
func BenchmarkRebuildDerivedIndexes(b *testing.B) {
	const users, perUser, textBytes = 10, 100, 20 << 10
	dir := b.TempDir()
	ps, err := store.NewPebbleStore(dir + "/pebble")
	if err != nil {
		b.Fatal(err)
	}
	defer ps.Close()
	bs, err := store.NewBlobStore(dir)
	if err != nil {
		b.Fatal(err)
	}
	mm, err := store.NewMetadataManager(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer mm.Close()
	sm, err := store.NewSearchManager(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer sm.Close()

	words := strings.Fields("lorem ipsum dolor sit amet consectetur adipiscing elit sed do eiusmod tempor incididunt ut labore et dolore magna aliqua")
	for u := range users {
		userID := fmt.Sprintf("bench%02d", u)
		if _, err := mm.System.DB().Exec(`INSERT OR IGNORE INTO users (id, username) VALUES (?, ?)`, userID, userID+"@example.com"); err != nil {
			b.Fatal(err)
		}
		for i := range perUser {
			var body strings.Builder
			for n := i + u; body.Len() < textBytes; n++ {
				body.WriteString(words[n%len(words)])
				body.WriteByte(' ')
				if n%12 == 0 {
					fmt.Fprintf(&body, "tok%d ", n*7919+u)
				}
			}
			raw := "From: a@example.test\r\nTo: b@example.test\r\nSubject: Message " + fmt.Sprint(i) + "\r\n\r\n" + body.String() + "\r\n"
			hash, err := bs.Put([]byte(raw))
			if err != nil {
				b.Fatal(err)
			}
			meta := &bongov1.MailMeta{Guid: fmt.Sprintf("m%04d", i), Subject: "Message " + fmt.Sprint(i), From: "a@example.test",
				To: []string{"b@example.test"}, ReceivedAt: int64(1700000000 + i),
				RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))}}
			val, _ := proto.Marshal(meta)
			if err := ps.Set([]byte("/user/"+userID+"/mail/"+meta.Guid), val); err != nil {
				b.Fatal(err)
			}
		}
	}

	b.ResetTimer()
	for b.Loop() {
		if err := sm.ResetUserIndexes(); err != nil {
			b.Fatal(err)
		}
		if err := rebuildDerivedIndexes(ps, bs, mm, sm, testLogger()); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(users*perUser)*float64(b.N)/b.Elapsed().Seconds(), "msgs/s")
}
