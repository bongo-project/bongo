package importer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func drain(t *testing.T, src MessageSource, folder string) (int, error) {
	t.Helper()
	msgs, errs := src.Messages(context.Background(), folder)
	n := 0
	for range msgs {
		n++
	}
	return n, <-errs
}

// A link in a tree somebody else prepared must not import another file of the
// person running the import.
func TestSourcesDoNotFollowLinks(t *testing.T) {
	private := t.TempDir()
	mail := []byte("From a@b Mon Jan  2 15:04:05 2006\nSubject: private\n\nbody\n")
	secret := filepath.Join(private, "secret")
	if err := os.WriteFile(secret, mail, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(private, "cur"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "cur", "1"), mail, 0o600); err != nil {
		t.Fatal(err)
	}
	link := func(target, name string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
		return name
	}
	dir := t.TempDir()

	for name, src := range map[string]MessageSource{
		"eml":  NewEMLSource([]string{link(secret, filepath.Join(dir, "a.eml"))}, "INBOX"),
		"mbox": NewMboxSource([]string{link(secret, filepath.Join(dir, "a.mbox"))}, "INBOX"),
	} {
		if n, err := drain(t, src, "INBOX"); n != 0 || err == nil {
			t.Errorf("%s: %d messages, err %v; want a refusal", name, n, err)
		}
	}

	link(secret, filepath.Join(dir, "md", "cur", "linked"))
	link(filepath.Join(private, "cur"), filepath.Join(dir, "md", "new"))
	if err := os.WriteFile(filepath.Join(dir, "md", "cur", "own"), mail, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := drain(t, NewMaildirSource(filepath.Join(dir, "md")), "INBOX"); n != 1 || err != nil {
		t.Errorf("maildir: %d messages, err %v; want only its own", n, err)
	}

	link(secret, filepath.Join(dir, "tb", "Inbox"))
	if err := os.WriteFile(filepath.Join(dir, "tb", "Work"), mail, 0o600); err != nil {
		t.Fatal(err)
	}
	tb, err := NewThunderbirdSource(filepath.Join(dir, "tb"))
	if err != nil {
		t.Fatal(err)
	}
	if folders, _ := tb.Folders(); len(folders) != 1 || folders[0] != "Work" {
		t.Errorf("thunderbird folders = %v, want only Work", folders)
	}
}
