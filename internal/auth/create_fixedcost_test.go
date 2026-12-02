package auth

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/bongo-project/bongo/internal/cluster"
	"github.com/bongo-project/bongo/internal/store"
)

// Creating an account the way the server does (profile and address through the
// FSM, the GAL entry it indexes, the default mailboxes) leaves no per-user
// SQLite or Bleve file: those are made by the first message, not the account.
func TestEmptyAccountCreationCreatesNoPerUserFiles(t *testing.T) {
	oldCost := PasswordHashCost
	PasswordHashCost = bcrypt.MinCost
	t.Cleanup(func() { PasswordHashCost = oldCost })

	dir := t.TempDir()
	mm, err := store.NewMetadataManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mm.Close() })
	sm, err := store.NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	ps, err := store.NewPebbleStore(dir + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	bs, err := store.NewBlobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	fsm := cluster.NewFSM(ps, bs, mm, slog.New(slog.NewTextHandler(io.Discard, nil)))
	fsm.SetSearchManager(sm)
	applier := &fsmApplier{fsm: fsm, ps: ps}

	userID, err := CreateUser(applier, mm, "carol@example.com", "Carol", "secret123", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.NewMailboxStore(ps, applier).EnsureDefaultMailboxes(userID); err != nil {
		t.Fatal(err)
	}

	// The account exists everywhere it should, so the check below is not
	// passing for want of a created account.
	gal, err := sm.SearchGAL("carol", 10, "x@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(gal) != 1 || gal[0].UserID != userID {
		t.Fatalf("GAL entries for the new account = %+v, want one", gal)
	}
	if _, err := ps.Get([]byte("/user/" + userID + "/mailbox/INBOX/meta")); err != nil {
		t.Fatalf("INBOX meta: %v", err)
	}

	for _, glob := range []string{
		filepath.Join(dir, "metadata", "users", "*"),
		filepath.Join(dir, "search", "users", "*"),
	} {
		got, err := filepath.Glob(glob)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("creating an account with no mail made per-user files: %v", got)
		}
	}
	if mm.OpenedTotal() != 0 || sm.OpenedTotal() != 0 {
		t.Errorf("creating an account opened per-user databases: metadata %d, search %d", mm.OpenedTotal(), sm.OpenedTotal())
	}
}
