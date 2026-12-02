package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	boundUsers   = 12
	boundMailsEa = 3
)

// newCappedEnv builds a test environment whose user database cache holds at
// most limit entries, plus a real search manager capped the same way.
func newCappedEnv(t *testing.T, limit int) (*fsmTestEnv, *store.SearchManager) {
	t.Helper()
	dir := t.TempDir()
	ps, err := store.NewPebbleStore(dir + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	bs, err := store.NewBlobStore(dir)
	if err != nil {
		ps.Close()
		t.Fatal(err)
	}
	mm, err := store.NewMetadataManager(dir, store.WithMaxOpen(limit))
	if err != nil {
		ps.Close()
		t.Fatal(err)
	}
	sm, err := store.NewSearchManager(dir, store.WithMaxOpenIndexes(limit))
	if err != nil {
		mm.Close()
		ps.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		sm.Close()
		mm.Close()
		ps.Close()
	})
	return &fsmTestEnv{pebble: ps, blobs: bs, metadata: mm, fsm: NewFSM(ps, bs, mm, testLogger()), dir: dir}, sm
}

func boundUser(i int) string { return fmt.Sprintf("bound%02d", i) }

// seedBoundMail writes MailMeta, a blob and an indexed (but unfilled) SQLite
// row for every user, then closes every database again so each test starts
// from an empty cache.
func seedBoundMail(t *testing.T, env *fsmTestEnv) {
	t.Helper()
	for u := range boundUsers {
		userID := boundUser(u)
		if _, err := env.metadata.System.DB().Exec(
			`INSERT OR IGNORE INTO users (id, username) VALUES (?, ?)`, userID, userID+"@example.com"); err != nil {
			t.Fatal(err)
		}
		for i := range boundMailsEa {
			guid := fmt.Sprintf("m%03d", i)
			hash, err := env.blobs.Put([]byte(rawTestMessage))
			if err != nil {
				t.Fatal(err)
			}
			meta := &bongov1.MailMeta{
				Guid: guid, Subject: "Hello", From: "sender@example.com",
				To: []string{userID + "@example.com"}, ReceivedAt: int64(1000 + i),
				RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(rawTestMessage))},
			}
			val, _ := proto.Marshal(meta)
			if err := env.pebble.Set([]byte("/user/"+userID+"/mail/"+guid), val); err != nil {
				t.Fatal(err)
			}
			if err := env.metadata.IndexMail(userID, guid, "Hello", "sender@example.com", meta.ReceivedAt, int64(len(rawTestMessage))); err != nil {
				t.Fatal(err)
			}
		}
		if err := env.metadata.CloseUser(userID); err != nil {
			t.Fatal(err)
		}
	}
}

// warmHot opens two users through the foreground path, as live traffic would.
func warmHot(t *testing.T, env *fsmTestEnv) {
	t.Helper()
	for _, u := range []string{boundUser(0), boundUser(1)} {
		if _, err := env.metadata.QueryToMe(u); err != nil {
			t.Fatal(err)
		}
	}
	if got := env.metadata.OpenCount(); got != 2 {
		t.Fatalf("warm cache holds %d, want 2", got)
	}
}

func TestHeaderBackfillBoundsOpenDatabases(t *testing.T) {
	const limit = 3
	env, _ := newCappedEnv(t, limit)
	seedBoundMail(t, env)
	warmHot(t, env)

	b := newTestHeaderBackfill(env, 2)
	want := boundUsers * boundMailsEa
	if got := b.RunPass(context.Background()); got != want {
		t.Fatalf("filled = %d, want %d", got, want)
	}
	if got := env.metadata.PeakOpen(); got > limit {
		t.Errorf("PeakOpen = %d, want <= %d", got, limit)
	}
	// The two hot users stay; the borrowed ones are closed again.
	if got := env.metadata.OpenCount(); got != 2 {
		t.Errorf("OpenCount after pass = %d, want 2 (the hot set)", got)
	}
	for u := range boundUsers {
		if n := len(pendingHeaders(t, env, boundUser(u))); n != 0 {
			t.Errorf("user %d still has %d pending rows", u, n)
		}
	}
}

func TestPreviewBackfillBoundsOpenDatabases(t *testing.T) {
	const limit = 3
	env, _ := newCappedEnv(t, limit)
	seedBoundMail(t, env)
	warmHot(t, env)

	b := newTestBackfill(env, 2)
	want := boundUsers * boundMailsEa
	if got := b.RunPass(context.Background()); got != want {
		t.Fatalf("filled = %d, want %d", got, want)
	}
	if got := env.metadata.PeakOpen(); got > limit {
		t.Errorf("PeakOpen = %d, want <= %d", got, limit)
	}
	if got := env.metadata.OpenCount(); got != 2 {
		t.Errorf("OpenCount after pass = %d, want 2 (the hot set)", got)
	}
	for u := range boundUsers {
		if n := pendingCount(t, env, boundUser(u)); n != 0 {
			t.Errorf("user %d still has %d pending previews", u, n)
		}
	}
}

// TestBackfillSmallCapWithForegroundTraffic runs a pass at cap 1 while another
// goroutine uses a different user: neither may starve the other, because the
// walker releases its pin before each pause.
func TestBackfillSmallCapWithForegroundTraffic(t *testing.T) {
	env, _ := newCappedEnv(t, 1)
	seedBoundMail(t, env)

	b := newTestHeaderBackfill(env, 1)
	b.pause = 5 * time.Millisecond
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := env.metadata.QueryToMe(boundUser(boundUsers - 1)); err != nil {
				done <- err
				return
			}
		}
	}()
	if got := b.RunPass(context.Background()); got != boundUsers*boundMailsEa {
		t.Fatalf("filled = %d", got)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatalf("foreground call failed: %v", err)
	}
	if got := env.metadata.PeakOpen(); got > 1 {
		t.Errorf("PeakOpen = %d, want <= 1", got)
	}
}

func TestRebuildDerivedIndexesBoundsOpenIndexes(t *testing.T) {
	const limit = 3
	big, bigSearch := newCappedEnv(t, 64)
	seedBoundMail(t, big)
	if err := checkDerivedIndexes(big.dir, big.pebble, big.blobs, big.metadata, bigSearch, testLogger(), false); err != nil {
		t.Fatal(err)
	}

	env, sm := newCappedEnv(t, limit)
	seedBoundMail(t, env)
	if err := checkDerivedIndexes(env.dir, env.pebble, env.blobs, env.metadata, sm, testLogger(), false); err != nil {
		t.Fatal(err)
	}

	if got := env.metadata.PeakOpen(); got > limit {
		t.Errorf("sqlite PeakOpen = %d, want <= %d", got, limit)
	}
	if got := sm.PeakOpen(); got > limit {
		t.Errorf("search PeakOpen = %d, want <= %d", got, limit)
	}
	// Rebuild borrows, so nothing it opened stays behind.
	if got := sm.OpenCount(); got != 0 {
		t.Errorf("search OpenCount after rebuild = %d, want 0", got)
	}
	if got := env.metadata.OpenCount(); got != 0 {
		t.Errorf("sqlite OpenCount after rebuild = %d, want 0", got)
	}

	// Same results as with a cap that never evicts.
	for u := range boundUsers {
		userID := boundUser(u)
		hits, err := sm.Search(userID, "pumpernickel", 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) != boundMailsEa {
			t.Errorf("%s: %d search hits, want %d", userID, len(hits), boundMailsEa)
		}
		bigHits, err := bigSearch.Search(userID, "pumpernickel", 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(bigHits) != len(hits) {
			t.Errorf("%s: capped rebuild found %d, uncapped %d", userID, len(hits), len(bigHits))
		}
		rows, err := env.metadata.QueryByType(userID, store.DocTypeMail)
		if err != nil {
			t.Fatal(err)
		}
		bigRows, err := big.metadata.QueryByType(userID, store.DocTypeMail)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != boundMailsEa || len(bigRows) != len(rows) {
			t.Errorf("%s: sqlite rows capped %d, uncapped %d, want %d", userID, len(rows), len(bigRows), boundMailsEa)
		}
		previews, err := env.metadata.MailPreviews(userID, []string{"m000", "m001", "m002"})
		if err != nil {
			t.Fatal(err)
		}
		if len(previews) != boundMailsEa {
			t.Errorf("%s: %d previews written, want %d", userID, len(previews), boundMailsEa)
		}
	}
}

// TestReconcilesOpenNoUserDatabases pins the finding that the reconcile
// passes read only Pebble and system.db: they must not open per-user state.
func TestReconcilesOpenNoUserDatabases(t *testing.T) {
	env, sm := newCappedEnv(t, 3)
	for u := range boundUsers {
		userID := boundUser(u)
		prof := &bongov1.UserProfile{Email: userID + "@example.com"}
		val, _ := proto.Marshal(prof)
		if err := env.pebble.Set([]byte("/user/"+userID+"/profile"), val); err != nil {
			t.Fatal(err)
		}
		if _, err := env.metadata.System.DB().Exec(
			`INSERT INTO users (id, username, enabled) VALUES (?, ?, 0)`, userID, prof.Email); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.metadata.System.DB().Exec(
		`INSERT INTO users (id, username) VALUES ('ghost', 'ghost@example.com')`); err != nil {
		t.Fatal(err)
	}
	if n, err := ReconcileUserEnabled(env.pebble, env.metadata, testLogger()); err != nil || n != boundUsers {
		t.Fatalf("ReconcileUserEnabled = %d, %v", n, err)
	}
	if n, err := ReconcileOrphanUsers(env.pebble, env.metadata, nil, testLogger()); err != nil || n != 1 {
		t.Fatalf("ReconcileOrphanUsers = %d, %v", n, err)
	}
	if got := env.metadata.OpenedTotal(); got != 0 {
		t.Errorf("reconcile opened %d user databases, want 0", got)
	}
	if got := sm.OpenedTotal(); got != 0 {
		t.Errorf("reconcile opened %d search indexes, want 0", got)
	}
}
