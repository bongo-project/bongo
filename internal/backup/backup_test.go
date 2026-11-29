package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// fakeBlobs serves fixed content per hash, whatever the name says.
type fakeBlobs map[string][]byte

func (f fakeBlobs) Get(hash string) (io.ReadCloser, error) {
	b, ok := f[hash]
	if !ok {
		return nil, fmt.Errorf("blob %s: %w", hash, store.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f fakeBlobs) Size(hash string) (int64, error) {
	b, ok := f[hash]
	if !ok {
		return 0, fmt.Errorf("blob %s: %w", hash, store.ErrNotFound)
	}
	return int64(len(b)), nil
}

type env struct {
	ps     *store.PebbleStore
	blobs  *store.BlobStore
	runner *Runner
	dir    string
	data   string
	h      map[string]string // label -> blob hash
	tick   time.Time
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (e *env) set(t *testing.T, key string, v []byte) {
	t.Helper()
	if err := e.ps.Set([]byte(key), v); err != nil {
		t.Fatal(err)
	}
}

func (e *env) blob(t *testing.T, label, content string) string {
	t.Helper()
	h, err := e.blobs.Put([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	e.h[label] = h
	return h
}

func (e *env) mail(t *testing.T, user, guid, mailbox string, uid int, subject, from string, at time.Time, raw string, atts ...string) {
	t.Helper()
	meta := &bongov1.MailMeta{Guid: guid, Subject: subject, From: from, ReceivedAt: at.Unix(),
		RawMessage: &bongov1.BlobRef{Hash: e.blob(t, guid, raw)}}
	for i, a := range atts {
		meta.Attachments = append(meta.Attachments, &bongov1.BlobRef{Hash: e.blob(t, fmt.Sprintf("%s-att%d", guid, i), a)})
	}
	e.set(t, "/user/"+user+"/mail/"+guid, mustMarshal(t, meta))
	e.set(t, fmt.Sprintf("/user/%s/mailbox/%s/msg/%010d", user, mailbox, uid),
		mustMarshal(t, &bongov1.MailboxMessage{Uid: uint32(uid), MailGuid: guid, InternalDate: at.Unix()}))
}

// newEnv builds a store with two accounts whose ids are prefixes of each other.
func newEnv(t *testing.T) *env {
	t.Helper()
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	data := t.TempDir()
	bs, err := store.NewBlobStore(data)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{ps: ps, blobs: bs, dir: filepath.Join(t.TempDir(), "bk"), data: data, h: map[string]string{},
		tick: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)}
	e.runner = NewRunner(func() (Snapshot, func() error) {
		s := ps.NewSnapshot()
		return s, s.Close
	}, bs, []string{data}, nil)
	e.runner.now = func() time.Time { e.tick = e.tick.Add(time.Second); return e.tick }

	for _, u := range []struct{ id, email string }{{"ab", "alice@example.com"}, {"abc", "bob@example.com"}} {
		e.set(t, "/user/"+u.id+"/profile", mustMarshal(t, &bongov1.UserProfile{Email: u.email, PasswordHash: []byte("HASH-" + u.id), TotpSecret: []byte("TOTP-" + u.id)}))
		e.set(t, "/user/"+u.id+"/preferences", []byte("prefs-"+u.id))
		e.set(t, "/system/address/"+u.email, mustMarshal(t, &bongov1.AddressRecord{UserId: u.id, Kind: "primary", Domain: "example.com"}))
	}
	e.set(t, "/system/address/alt@example.com", mustMarshal(t, &bongov1.AddressRecord{UserId: "ab", Kind: "alias", Domain: "example.com"}))
	e.set(t, "/system/address/team@example.com", mustMarshal(t, &bongov1.AddressRecord{Kind: "group", GroupId: "g1", Domain: "example.com"}))
	e.set(t, "/system/alias/sales@example.com", []byte("alice@example.com"))
	e.set(t, "/system/alias/other@example.com", []byte("bob@example.com"))

	day := func(d int) time.Time { return time.Date(2026, 3, d, 12, 0, 0, 0, time.UTC) }
	e.mail(t, "ab", "m1", "INBOX", 1, "Quarterly Report", "Carol <carol@corp.example>", day(1), "raw one", "attachment one")
	e.mail(t, "ab", "m2", "INBOX", 2, "Lunch?", "Dave <dave@friends.example>", day(10), "raw two")
	e.mail(t, "ab", "m3", "Archive/2026", 1, "quarterly numbers", "Carol <carol@corp.example>", day(20), "raw three")
	e.mail(t, "abc", "b1", "INBOX", 1, "Bob only", "x@y.example", day(5), "bob raw")

	// Credentials and worker state that must stay out.
	e.set(t, "/user/ab/apppassword/AAAAAA", []byte("app-hash"))
	e.set(t, "/user/ab/devicelink/abcd", []byte("ticket"))
	e.set(t, "/user/ab/fetchstate/f1", []byte("state"))
	e.set(t, "/user/ab/fetch/f1", mustMarshal(t, &bongov1.FetchAccount{Host: "pop.example", Username: "alice", Generation: 3,
		Credential: &bongov1.FetchCredential{KeyId: "k", Ciphertext: []byte("SEALED")}}))
	e.set(t, "/user/ab/fetchseen/f1/00ff", []byte("seen"))
	// Keys of the other account.
	e.set(t, "/user/abc/apppassword/BBBBBB", []byte("bob-app"))

	// Grants: ab gave one, ab holds one, abc gave one to someone else.
	cal := func(owner, res, grantee string) {
		g := mustMarshal(t, &bongov1.Grant{Level: "read", State: "accepted", GrantedBy: owner})
		e.set(t, string(store.ACLKey(store.ACLKindCalendar, owner, res, grantee)), g)
		e.set(t, string(store.ACLRevKey(store.ACLKindCalendar, owner, res, grantee)), nil)
	}
	cal("ab", "cal1", store.GranteeUser("abc"))
	cal("abc", "cal2", store.GranteeUser("ab"))
	cal("abc", "cal3", store.GranteeUser("zed"))

	// Groups.
	e.set(t, "/system/groupmember/ab/g1", nil)
	e.set(t, "/system/groupmember/abc/g2", nil)
	e.set(t, "/system/group/g1", mustMarshal(t, &bongov1.Group{Id: "g1", Address: "team@example.com", MemberIds: []string{"ab"}}))
	e.set(t, "/system/group/g2", mustMarshal(t, &bongov1.Group{Id: "g2", Address: "other-team@example.com"}))

	// Not user keys.
	e.set(t, "/system/domain/example.com/dkim", []byte("DKIM-PRIVATE"))
	e.set(t, "/system/acme/cert", []byte("ACME"))
	e.set(t, "/system/raft/applied_index", []byte{0, 0, 0, 0, 0, 0, 0, 42})
	return e
}

// keyFile returns the records of the newest complete backup of a user.
func (e *env) keyFile(t *testing.T, m *Manifest) map[string][]byte {
	t.Helper()
	f, err := os.Open(filepath.Join(e.dir, usersDir, m.UserID, m.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	kr, err := NewKeyReader(f)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for {
		k, v, err := kr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out[string(k)] = v
	}
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestBackupMatchesPebbleAndExcludesCredentials(t *testing.T) {
	e := newEnv(t)
	m, err := e.runner.Run(context.Background(), e.dir, "Alice@Example.com")
	if err != nil {
		t.Fatal(err)
	}
	got := e.keyFile(t, m)

	want := []string{
		"/user/ab/fetch/f1",
		"/user/ab/fetchseen/f1/00ff",
		"/user/ab/mail/m1", "/user/ab/mail/m2", "/user/ab/mail/m3",
		"/user/ab/mailbox/Archive/2026/msg/0000000001",
		"/user/ab/mailbox/INBOX/msg/0000000001",
		"/user/ab/mailbox/INBOX/msg/0000000002",
		"/user/ab/preferences",
		"/user/ab/profile",
		"/system/address/alice@example.com",
		"/system/address/alt@example.com",
		"/system/alias/sales@example.com",
		string(store.ACLKey(store.ACLKindCalendar, "ab", "cal1", "u:abc")),
		string(store.ACLRevKey(store.ACLKindCalendar, "abc", "cal2", "u:ab")),
		string(store.ACLKey(store.ACLKindCalendar, "abc", "cal2", "u:ab")),
		"/system/groupmember/ab/g1",
		"/system/group/g1",
	}
	sort.Strings(want)
	if diff := keysOf(got); strings.Join(diff, "\n") != strings.Join(want, "\n") {
		t.Fatalf("key set differs\n got: %q\nwant: %q", diff, want)
	}
	if m.KeyCount != len(want) {
		t.Errorf("key_count = %d, want %d", m.KeyCount, len(want))
	}

	// Every backed-up value equals Pebble's, except the fetch account.
	for k, v := range got {
		if k == "/user/ab/fetch/f1" {
			var acct bongov1.FetchAccount
			if err := proto.Unmarshal(v, &acct); err != nil {
				t.Fatal(err)
			}
			if acct.Credential != nil || bytes.Contains(v, []byte("SEALED")) {
				t.Error("sealed credential reached the backup")
			}
			if acct.Host != "pop.example" || acct.Generation != 3 || acct.Username != "alice" {
				t.Errorf("fetch account fields lost: %+v", &acct)
			}
			continue
		}
		pv, err := e.ps.Get([]byte(k))
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if !bytes.Equal(pv, v) {
			t.Errorf("%s differs from Pebble", k)
		}
	}
	for k := range got {
		for _, bad := range []string{"apppassword", "devicelink", "fetchstate", "/dkim", "/acme/", "/user/abc/"} {
			if strings.Contains(k, bad) {
				t.Errorf("excluded key %s in backup", k)
			}
		}
	}

	if m.AppliedIndex != 42 || m.UserID != "ab" || m.Address != "alice@example.com" {
		t.Errorf("manifest: %+v", m)
	}
	// Blobs: m1 raw + attachment, m2 raw, m3 raw.
	if m.BlobCount != 4 || m.BlobsCopied != 4 {
		t.Errorf("blobs: %+v", m)
	}
	for _, label := range []string{"m1", "m1-att0", "m2", "m3"} {
		h := e.h[label]
		b, err := os.ReadFile(filepath.Join(e.dir, "blobs", h[:2], h))
		if err != nil {
			t.Fatalf("blob %s: %v", label, err)
		}
		if len(b) == 0 {
			t.Errorf("blob %s empty", label)
		}
	}
	if _, err := os.Stat(filepath.Join(e.dir, "blobs", e.h["b1"][:2], e.h["b1"])); err == nil {
		t.Error("another account's blob was copied")
	}
}

func TestBackupByUserIDAndUnknown(t *testing.T) {
	e := newEnv(t)
	m, err := e.runner.Run(context.Background(), e.dir, "abc")
	if err != nil || m.Address != "bob@example.com" {
		t.Fatalf("by id: %v %+v", err, m)
	}
	for _, who := range []string{"nobody@example.com", "nobody", "team@example.com", "../etc", ""} {
		if _, err := e.runner.Run(context.Background(), e.dir, who); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("%q: err = %v", who, err)
		}
	}
}

func TestBackupPermissions(t *testing.T) {
	e := newEnv(t)
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	if _, err := e.runner.Run(context.Background(), e.dir, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(e.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", p, info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, lockName)); err == nil {
		t.Error("lock file left behind")
	}
}

func TestSnapshotIgnoresWritesDuringBackup(t *testing.T) {
	e := newEnv(t)
	e.runner.afterSnapshot = func() {
		meta := &bongov1.MailMeta{Guid: "late", Subject: "late", RawMessage: &bongov1.BlobRef{Hash: strings.Repeat("e", 64)}}
		e.set(t, "/user/ab/mail/late", mustMarshal(t, meta))
		e.set(t, "/user/ab/preferences", []byte("changed"))
		if err := e.ps.Delete([]byte("/user/ab/mail/m2")); err != nil {
			t.Error(err)
		}
	}
	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	got := e.keyFile(t, m)
	if _, ok := got["/user/ab/mail/late"]; ok {
		t.Error("a write made after the snapshot is in the backup")
	}
	if _, ok := got["/user/ab/mail/m2"]; !ok {
		t.Error("a delete made after the snapshot removed the key from the backup")
	}
	if string(got["/user/ab/preferences"]) != "prefs-ab" {
		t.Errorf("preferences = %q", got["/user/ab/preferences"])
	}

	e.runner.afterSnapshot = nil
	m2, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	got2 := e.keyFile(t, m2)
	if _, ok := got2["/user/ab/mail/late"]; !ok {
		t.Error("a later backup lacks the new key")
	}
	if m2.BlobsMissing != 1 {
		t.Errorf("the late message names a blob nobody has: missing = %d", m2.BlobsMissing)
	}
}

func TestSecondBackupCopiesNoBlobs(t *testing.T) {
	e := newEnv(t)
	m1, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil || m1.BlobsCopied != 4 {
		t.Fatalf("first: %v %+v", err, m1)
	}
	mt := map[string]time.Time{}
	for _, h := range e.h {
		if fi, err := os.Stat(filepath.Join(e.dir, "blobs", h[:2], h)); err == nil {
			mt[h] = fi.ModTime()
		}
	}
	time.Sleep(20 * time.Millisecond)
	m2, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m2.BlobsCopied != 0 || m2.BlobCount != 4 {
		t.Fatalf("second: %+v", m2)
	}
	for h, was := range mt {
		fi, err := os.Stat(filepath.Join(e.dir, "blobs", h[:2], h))
		if err != nil || !fi.ModTime().Equal(was) {
			t.Errorf("blob %s was rewritten", h)
		}
	}
	// Two runs, two timestamped key files, two manifests.
	ents, _ := os.ReadDir(filepath.Join(e.dir, usersDir, "ab"))
	if len(ents) != 4 {
		t.Errorf("files = %d", len(ents))
	}
	// A new message copies only its own blob.
	e.mail(t, "ab", "m4", "INBOX", 3, "New", "n@n.example", e.tick, "raw four")
	m3, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil || m3.BlobsCopied != 1 {
		t.Fatalf("third: %v %+v", err, m3)
	}
}

func TestCorruptSourceBlobIsRefused(t *testing.T) {
	e := newEnv(t)
	good := e.h["m2"]
	bad := e.h["m3"]
	e.runner.Blobs = fakeBlobs{
		good:           []byte("raw two"),
		bad:            []byte("tampered"),
		e.h["m1"]:      []byte("raw one"),
		e.h["m1-att0"]: []byte("attachment one"),
	}
	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m.BlobsCorrupt != 1 || m.BlobsCopied != 3 {
		t.Fatalf("manifest: %+v", m)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "blobs", bad[:2], bad)); err == nil {
		t.Error("corrupt blob stored under its name")
	}
	ents, _ := os.ReadDir(filepath.Join(e.dir, "blobs", bad[:2]))
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), ".tmp") {
			t.Errorf("temp file left: %s", en.Name())
		}
	}
}

func TestMissingSourceBlobIsCountedNotFatal(t *testing.T) {
	e := newEnv(t)
	if err := e.blobs.Delete(e.h["m2"]); err != nil {
		t.Fatal(err)
	}
	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m.BlobsMissing != 1 || m.BlobsCopied != 3 {
		t.Fatalf("manifest: %+v", m)
	}
}

func TestLockAndConcurrency(t *testing.T) {
	e := newEnv(t)
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(e.dir, lockName)
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), lockName) {
		t.Fatalf("stale lock: %v", err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Error("a lock we did not take was removed")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	// A second run started while the first is past its snapshot is refused.
	var inner error
	e.runner.afterSnapshot = func() {
		_, inner = e.runner.Run(context.Background(), e.dir, "bob@example.com")
	}
	if _, err := e.runner.Run(context.Background(), e.dir, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(inner, ErrBusy) {
		t.Fatalf("overlapping run: %v", inner)
	}
}

func TestRunRefusesDataDir(t *testing.T) {
	e := newEnv(t)
	_, err := e.runner.Run(context.Background(), filepath.Join(e.data, "backups"), "alice@example.com")
	if !errors.Is(err, ErrInvalidDir) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.data, "backups")); err == nil {
		t.Error("directory created inside the data dir")
	}
}

func TestRunStopsWhenCancelled(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.runner.Run(ctx, e.dir, "alice@example.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(e.dir, usersDir, "ab"))
	if len(ents) != 0 {
		t.Errorf("a cancelled run left files: %v", ents)
	}
}

func TestSearch(t *testing.T) {
	e := newEnv(t)
	if _, err := e.runner.Run(context.Background(), e.dir, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	subjects := func(q Query) []string {
		t.Helper()
		q.User = "alice@example.com"
		r, err := Search(e.dir, q, e.data)
		if err != nil {
			t.Fatalf("%+v: %v", q, err)
		}
		var out []string
		for _, h := range r.Items {
			out = append(out, h.Subject)
		}
		return out
	}
	tests := []struct {
		name string
		q    Query
		want []string
	}{
		{"all newest first", Query{}, []string{"quarterly numbers", "Lunch?", "Quarterly Report"}},
		{"subject is case-insensitive", Query{Subject: "QUARTERLY"}, []string{"quarterly numbers", "Quarterly Report"}},
		{"sender", Query{Sender: "friends.example"}, []string{"Lunch?"}},
		{"subject and sender", Query{Subject: "quarterly", Sender: "CAROL"}, []string{"quarterly numbers", "Quarterly Report"}},
		{"since date", Query{Since: "2026-03-10"}, []string{"quarterly numbers", "Lunch?"}},
		{"until date covers the day", Query{Until: "2026-03-10"}, []string{"Lunch?", "Quarterly Report"}},
		{"range", Query{Since: "2026-03-05", Until: "2026-03-15"}, []string{"Lunch?"}},
		{"rfc3339", Query{Since: "2026-03-10T12:00:01Z"}, []string{"quarterly numbers"}},
		{"no match", Query{Subject: "zzz"}, nil},
		{"limit", Query{Limit: 1}, []string{"quarterly numbers"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := subjects(tt.q); strings.Join(got, "|") != strings.Join(tt.want, "|") {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}

	r, _ := Search(e.dir, Query{User: "alice@example.com", Limit: 2}, e.data)
	if !r.Truncated || r.Matched != 3 || len(r.Items) != 2 {
		t.Errorf("truncation: %+v", r)
	}
	r, _ = Search(e.dir, Query{User: "alice@example.com", Limit: 99999}, e.data)
	if r.Truncated {
		t.Errorf("limit clamp: %+v", r)
	}
	if r.Items[0].Mailbox != "Archive/2026" || r.Items[0].GUID != "m3" {
		t.Errorf("hit: %+v", r.Items[0])
	}

	for _, bad := range []Query{{Since: "yesterday"}, {Until: "2026-13-45"}} {
		bad.User = "alice@example.com"
		if _, err := Search(e.dir, bad, e.data); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestSearchFindsDeletedUserFromManifest(t *testing.T) {
	e := newEnv(t)
	if _, err := e.runner.Run(context.Background(), e.dir, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"/user/ab/profile", "/system/address/alice@example.com"} {
		if err := e.ps.Delete([]byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	for _, who := range []string{"alice@example.com", "ALICE@example.com", "ab"} {
		r, err := Search(e.dir, Query{User: who}, e.data)
		if err != nil || len(r.Items) != 3 || r.UserID != "ab" {
			t.Fatalf("%s: %v %+v", who, err, r)
		}
	}
	// "a" is a prefix of the id, not a match.
	if _, err := Search(e.dir, Query{User: "a"}, e.data); !errors.Is(err, ErrNoBackup) {
		t.Errorf("prefix id: %v", err)
	}
	if _, err := Search(e.dir, Query{User: "bob@example.com"}, e.data); !errors.Is(err, ErrNoBackup) {
		t.Errorf("unbacked user: %v", err)
	}
}

func TestSearchUsesNewestCompleteBackupAndIgnoresPartial(t *testing.T) {
	e := newEnv(t)
	if _, err := e.runner.Run(context.Background(), e.dir, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	e.mail(t, "ab", "m9", "INBOX", 9, "Newer mail", "n@n.example", time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), "raw nine")
	m2, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Search(e.dir, Query{User: "ab"}, e.data)
	if err != nil || len(r.Items) != 4 || r.BackupAt != m2.CreatedAt {
		t.Fatalf("%v %+v", err, r)
	}
	// A key file without a manifest (a crashed run) is never chosen.
	stray := filepath.Join(e.dir, usersDir, "ab", "keys-29990101T000000.000000000Z.bkv")
	if err := os.WriteFile(stray, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err = Search(e.dir, Query{User: "ab"}, e.data)
	if err != nil || len(r.Items) != 4 {
		t.Fatalf("with stray key file: %v", err)
	}
}

func TestSearchDetectsTamperedKeyFile(t *testing.T) {
	e := newEnv(t)
	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(e.dir, usersDir, "ab", m.KeyFile)
	b, _ := os.ReadFile(p)
	b[len(b)-1] ^= 0xff
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Search(e.dir, Query{User: "ab"}, e.data); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
}

func TestSearchRefusesForbiddenDir(t *testing.T) {
	e := newEnv(t)
	if _, err := Search(e.data, Query{User: "ab"}, e.data); !errors.Is(err, ErrInvalidDir) {
		t.Fatalf("err = %v", err)
	}
}

// Growth ratio, not a wall-clock bound: ten times the messages must not take
// anywhere near a hundred times as long.
func TestSearchScalesLinearly(t *testing.T) {
	e := newEnv(t)
	build := func(n int) time.Duration {
		dir := filepath.Join(t.TempDir(), "bk")
		var buf bytes.Buffer
		kw, _ := NewKeyWriter(&buf)
		_ = kw.Write([]byte("/user/ab/profile"), mustMarshal(t, &bongov1.UserProfile{Email: "alice@example.com"}))
		for i := range n {
			g := fmt.Sprintf("g%d", i)
			_ = kw.Write([]byte("/user/ab/mail/"+g), mustMarshal(t, &bongov1.MailMeta{Guid: g, Subject: "s", From: "f", ReceivedAt: int64(i)}))
			_ = kw.Write([]byte(fmt.Sprintf("/user/ab/mailbox/INBOX/msg/%010d", i)), mustMarshal(t, &bongov1.MailboxMessage{MailGuid: g}))
		}
		tr, err := openTree(mustResolve(t, dir), true)
		if err != nil {
			t.Fatal(err)
		}
		defer tr.Close()
		writeFixture(t, tr, "ab", "alice@example.com", buf.Bytes(), e.tick)
		start := time.Now()
		if _, err := Search(dir, Query{User: "ab", Limit: 10}); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	small, large := build(2000), build(20000)
	if ratio := float64(large) / float64(small+1); ratio > 60 {
		t.Fatalf("20000 messages took %.0fx the time of 2000", ratio)
	}
}
