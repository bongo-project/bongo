package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// logBuffer returns a logger writing text lines to a buffer.
func logBuffer() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// noFiles fails when the user's directory holds any manifest, key file or
// temporary file.
func noRunFiles(t *testing.T, dir, userID string) {
	t.Helper()
	ents, _ := os.ReadDir(filepath.Join(dir, usersDir, userID))
	if len(ents) != 0 {
		t.Errorf("a stopped run left files: %v", ents)
	}
}

// --- 1. Logs and errors carry no key text ---------------------------------

func TestCollectErrorsNameKindAndUserOnly(t *testing.T) {
	e := newEnv(t)
	// A damaged mail record whose key would leak a folder-ish guid.
	e.set(t, "/user/ab/mail/secret-guid-alice@example.com", []byte{0xff, 0xff, 0xff})
	_, err := e.runner.Run(context.Background(), e.dir, "ab")
	if err == nil {
		t.Fatal("damaged mail meta accepted")
	}
	if strings.Contains(err.Error(), "secret-guid") || strings.Contains(err.Error(), "/user/") {
		t.Errorf("error carries key text: %v", err)
	}
	if !strings.Contains(err.Error(), "account record of user ab") || !strings.Contains(err.Error(), "mail meta") {
		t.Errorf("error does not name kind and user: %v", err)
	}
	noRunFiles(t, e.dir, "ab")
}

func TestKeyWriterOversizeErrorHasNoKey(t *testing.T) {
	kw, err := NewKeyWriter(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	err = kw.Write([]byte("/system/address/someone@example.com"), make([]byte, MaxValueLen+1))
	if err == nil {
		t.Fatal("oversize value accepted")
	}
	if strings.Contains(err.Error(), "someone") || strings.Contains(err.Error(), "/system/") {
		t.Errorf("error carries key text: %v", err)
	}
}

func TestBlobProblemsAreLoggedAsCounts(t *testing.T) {
	e := newEnv(t)
	logger, buf := logBuffer()
	e.runner.Logger = logger
	e.runner.Blobs = fakeBlobs{
		e.h["m1"]:      []byte("raw one"),
		e.h["m1-att0"]: []byte("attachment one"),
		e.h["m3"]:      []byte("tampered"), // corrupt
		// m2 missing
	}
	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m.BlobsMissing != 1 || m.BlobsCorrupt != 1 {
		t.Fatalf("manifest: %+v", m)
	}
	out := buf.String()
	for _, h := range []string{e.h["m2"], e.h["m3"]} {
		if strings.Contains(out, h) {
			t.Errorf("log names blob %s:\n%s", h, out)
		}
	}
	if !strings.Contains(out, `msg="backup: blobs no longer on this node" user_id=ab count=1`) ||
		!strings.Contains(out, `msg="backup: blobs refused, content does not match their name" user_id=ab count=1`) {
		t.Errorf("count lines missing:\n%s", out)
	}
	if strings.Contains(out, "alice@example.com") {
		t.Errorf("log carries an address:\n%s", out)
	}
}

// --- 2. Undecodable records and manifests are skipped ---------------------

func TestUndecodableAddressRecordIsSkipped(t *testing.T) {
	e := newEnv(t)
	logger, buf := logBuffer()
	e.runner.Logger = logger
	e.set(t, "/system/address/zed-secret@example.com", []byte{0xff, 0xff, 0xff})

	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatalf("another account's damaged record failed the backup: %v", err)
	}
	if m.RecordsSkipped != 0 {
		t.Errorf("records_skipped = %d for a record that is not the user's", m.RecordsSkipped)
	}
	if got := e.keyFile(t, m); got["/system/address/alt@example.com"] == nil {
		t.Error("the user's other address record is missing")
	}
	out := buf.String()
	if !strings.Contains(out, "kind=address count=1 own=0") || strings.Contains(out, "zed-secret") {
		t.Errorf("skip line:\n%s", out)
	}

	// The user's own primary record damaged: the backup (by user id) still
	// runs and the manifest says one record is missing.
	e.set(t, "/system/address/alice@example.com", []byte{0xff, 0xff, 0xff})
	m, err = e.runner.Run(context.Background(), e.dir, "ab")
	if err != nil {
		t.Fatal(err)
	}
	if m.RecordsSkipped != 1 {
		t.Errorf("records_skipped = %d, want 1", m.RecordsSkipped)
	}
	if _, ok := e.keyFile(t, m)["/system/address/alice@example.com"]; ok {
		t.Error("an undecodable record was written")
	}
}

func TestSearchSkipsDamagedAndForeignManifests(t *testing.T) {
	e := newEnv(t)
	ma, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.runner.Run(context.Background(), e.dir, "bob@example.com"); err != nil {
		t.Fatal(err)
	}
	// Damage bob's manifest, and plant a copy of alice's under another id.
	bobDir := filepath.Join(e.dir, usersDir, "abc")
	ents, _ := os.ReadDir(bobDir)
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), "manifest-") {
			if err := os.WriteFile(filepath.Join(bobDir, en.Name()), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	src := filepath.Join(e.dir, usersDir, "ab", "manifest-"+strings.TrimSuffix(strings.TrimPrefix(ma.KeyFile, "keys-"), ".bkv")+".json")
	body, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.dir, usersDir, "zzz"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, usersDir, "zzz", "manifest-20990101T000000.000000000Z.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	logger, buf := logBuffer()
	r, err := Search(e.dir, Query{User: "alice@example.com", Logger: logger}, e.data)
	if err != nil {
		t.Fatalf("one damaged manifest failed the search of another account: %v", err)
	}
	if len(r.Items) != 3 || r.SkippedManifests != 2 || r.UserID != "ab" {
		t.Fatalf("result: %+v", r)
	}
	out := buf.String()
	if !strings.Contains(out, "user_id=abc count=1") || !strings.Contains(out, "user_id=zzz count=1") {
		t.Errorf("skip lines:\n%s", out)
	}
	if strings.Contains(out, "@example.com") || strings.Contains(out, "manifest-") {
		t.Errorf("skip line carries an address or file name:\n%s", out)
	}
	if _, err := Search(e.dir, Query{User: "bob@example.com", Logger: logger}, e.data); !errors.Is(err, ErrNoBackup) {
		t.Errorf("bob with only a damaged manifest: %v", err)
	}
}

// --- 3. Calendar credentials are stripped ---------------------------------

func TestCalendarSecretsAreStripped(t *testing.T) {
	e := newEnv(t)
	e.set(t, "/user/ab/calendar/c1", mustMarshal(t, &bongov1.Calendar{Guid: "c1", Name: "Work", Published: true,
		PublishToken: []byte("PUBTOKEN-0123456789abcdef"), PublishDetail: "busy", PublishPasswordHash: "$2a$10$FEEDHASH"}))
	e.set(t, "/user/ab/calendar/c2", mustMarshal(t, &bongov1.Calendar{Guid: "c2", Name: "Holidays",
		Subscription: &bongov1.CalendarSubscription{SourceUrl: "https://user:PASSWD@feeds.example:8443/u/FEEDTOKEN/cal.ics?key=QUERYSECRET#frag",
			Etag: "e1", EventCount: 7}}))
	e.set(t, "/user/ab/calendar/c3", mustMarshal(t, &bongov1.Calendar{Guid: "c3", Name: "Plain"}))

	m, err := e.runner.Run(context.Background(), e.dir, "ab")
	if err != nil {
		t.Fatal(err)
	}
	recs := e.keyFile(t, m)
	var c1, c2, c3 bongov1.Calendar
	for k, c := range map[string]*bongov1.Calendar{"/user/ab/calendar/c1": &c1, "/user/ab/calendar/c2": &c2, "/user/ab/calendar/c3": &c3} {
		v, ok := recs[k]
		if !ok {
			t.Fatalf("%s missing", k)
		}
		if err := proto.Unmarshal(v, c); err != nil {
			t.Fatal(err)
		}
	}
	if c1.Published || len(c1.PublishToken) != 0 || c1.PublishPasswordHash != "" {
		t.Errorf("publish credentials kept: %+v", &c1)
	}
	if c1.Name != "Work" || c1.PublishDetail != "busy" {
		t.Errorf("non-secret fields lost: %+v", &c1)
	}
	if got := c2.GetSubscription().GetSourceUrl(); got != "https://feeds.example:8443" {
		t.Errorf("source_url = %q, want scheme and host", got)
	}
	if c2.GetSubscription().GetEventCount() != 7 || c2.Name != "Holidays" {
		t.Errorf("subscription state lost: %+v", &c2)
	}
	if c3.Name != "Plain" {
		t.Errorf("plain calendar: %+v", &c3)
	}
	raw, err := os.ReadFile(filepath.Join(e.dir, usersDir, "ab", m.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"PUBTOKEN", "FEEDHASH", "PASSWD", "FEEDTOKEN", "QUERYSECRET"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("key file holds %s", secret)
		}
	}
}

func TestURLOrigin(t *testing.T) {
	tests := []struct{ in, want string }{
		{"https://feeds.example/a/b?c=d", "https://feeds.example"},
		{"https://u:p@feeds.example:8443/x", "https://feeds.example:8443"},
		{"webcal://cal.example/x.ics", "webcal://cal.example"},
		{"not a url", ""},
		{"/relative/only", ""},
		{"", ""},
		{"https://[::1", ""},
	}
	for _, tt := range tests {
		if got := urlOrigin(tt.in); got != tt.want {
			t.Errorf("urlOrigin(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// --- 4. Low disk ----------------------------------------------------------

func TestRunRefusesToStartWhenDiskLow(t *testing.T) {
	e := newEnv(t)
	var seen string
	e.runner.LowDisk = func(target string) bool { seen = target; return true }
	if _, err := e.runner.Run(context.Background(), e.dir, "ab"); !errors.Is(err, ErrLowDisk) {
		t.Fatalf("err = %v, want ErrLowDisk", err)
	}
	if seen == "" || !filepath.IsAbs(seen) {
		t.Errorf("LowDisk was given %q, want the resolved backup directory", seen)
	}
	if _, err := os.Stat(filepath.Join(e.dir, lockName)); err == nil {
		t.Error("lock left behind")
	}
	noRunFiles(t, e.dir, "ab")
}

func TestRunStopsBetweenBlobsWhenDiskGetsLow(t *testing.T) {
	e := newEnv(t)
	var calls atomic.Int32
	// The start check and the check before the first blob pass; the next
	// check (before the second blob) finds the disk low.
	e.runner.LowDisk = func(string) bool { return calls.Add(1) > 2 }
	_, err := e.runner.Run(context.Background(), e.dir, "ab")
	if !errors.Is(err, ErrLowDisk) {
		t.Fatalf("err = %v, want ErrLowDisk", err)
	}
	if calls.Load() != 3 {
		t.Errorf("LowDisk called %d times, want 3", calls.Load())
	}
	noRunFiles(t, e.dir, "ab")
	// The partial run is invisible to search (and so to restore).
	if _, err := Search(e.dir, Query{User: "ab"}, e.data); !errors.Is(err, ErrNoBackup) {
		t.Errorf("search of a stopped run: %v", err)
	}
	// One blob made it; that is fine (content-addressed), but no temp file.
	var tmp []string
	_ = filepath.WalkDir(filepath.Join(e.dir, blobsDir), func(p string, d fs.DirEntry, _ error) error {
		if d != nil && strings.HasPrefix(d.Name(), ".tmp") {
			tmp = append(tmp, p)
		}
		return nil
	})
	if len(tmp) != 0 {
		t.Errorf("temp files left: %v", tmp)
	}
}

func TestLowDiskCheck(t *testing.T) {
	errFree := errors.New("statfs failed")
	tests := []struct {
		name    string
		dataLow func() bool
		minFree uint64
		free    uint64
		freeErr error
		want    bool
	}{
		{"all fine", func() bool { return false }, 100, 1000, nil, false},
		{"data dir low", func() bool { return true }, 100, 1000, nil, true},
		{"target below threshold", nil, 100, 99, nil, true},
		{"target at threshold", nil, 100, 100, nil, false},
		{"check off", nil, 0, 0, nil, false},
		{"statfs error fails open", nil, 100, 0, errFree, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var asked string
			check := LowDiskCheck(tt.dataLow, tt.minFree, func(dir string) (uint64, error) { asked = dir; return tt.free, tt.freeErr })
			if got := check("/backups"); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			if tt.minFree > 0 && (tt.dataLow == nil || !tt.dataLow()) && asked != "/backups" {
				t.Errorf("free space asked for %q, want the target", asked)
			}
		})
	}
}

// --- 5. The snapshot is closed before blobs are copied --------------------

// watchedBlobs records whether the snapshot was still open when a blob was
// first touched.
type watchedBlobs struct {
	BlobSource
	closed      *atomic.Bool
	openAtFirst atomic.Int32 // 0 untouched, 1 closed at first touch, 2 open
}

func (w *watchedBlobs) touch() {
	state := int32(2)
	if w.closed.Load() {
		state = 1
	}
	w.openAtFirst.CompareAndSwap(0, state)
}

func (w *watchedBlobs) Get(h string) (io.ReadCloser, error) { w.touch(); return w.BlobSource.Get(h) }
func (w *watchedBlobs) Size(h string) (int64, error)        { w.touch(); return w.BlobSource.Size(h) }

func TestSnapshotClosedBeforeFirstBlobCopy(t *testing.T) {
	e := newEnv(t)
	var closed atomic.Bool
	var closes atomic.Int32
	inner := e.runner.Snapshot
	e.runner.Snapshot = func() (Snapshot, func() error) {
		s, c := inner()
		return s, func() error { closes.Add(1); closed.Store(true); return c() }
	}
	wb := &watchedBlobs{BlobSource: e.blobs, closed: &closed}
	e.runner.Blobs = wb
	hookSawClosed := false
	e.runner.beforeBlobs = func() { hookSawClosed = closed.Load() }

	m, err := e.runner.Run(context.Background(), e.dir, "ab")
	if err != nil {
		t.Fatal(err)
	}
	if !hookSawClosed {
		t.Error("snapshot still open when blob copying began")
	}
	if got := wb.openAtFirst.Load(); got != 1 {
		t.Errorf("first blob touched with the snapshot open (state %d)", got)
	}
	if closes.Load() != 1 {
		t.Errorf("snapshot closed %d times, want once", closes.Load())
	}
	if m.AppliedIndex != 42 || m.BlobsCopied != 4 {
		t.Errorf("manifest: %+v", m)
	}

	// An early failure still closes it, once.
	closes.Store(0)
	if _, err := e.runner.Run(context.Background(), e.dir, "nobody"); !errors.Is(err, ErrUserNotFound) {
		t.Fatal(err)
	}
	if closes.Load() != 1 {
		t.Errorf("snapshot closed %d times after a failed run, want once", closes.Load())
	}
}

// --- 7. Planted files -----------------------------------------------------

func TestStageUsesExclusiveRandomNames(t *testing.T) {
	dir := t.TempDir()
	tr, err := openTree(mustResolve(t, dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	a, err := tr.stage("users/x")
	if err != nil {
		t.Fatal(err)
	}
	b, err := tr.stage("users/x")
	if err != nil {
		t.Fatal(err)
	}
	if a.tmp == b.tmp {
		t.Errorf("two stages share the temporary name %s", a.tmp)
	}
	a.Abort()
	b.Abort()

	// A symlink planted at the (here predictable) temporary name is never
	// followed or truncated.
	orig := tmpSuffix
	t.Cleanup(func() { tmpSuffix = orig })
	tmpSuffix = func() (string, error) { return "fixed", nil }
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, usersDir, ".tmp-x-fixed")); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.stage("users/x"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("stage over a planted symlink: %v", err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "keep me" {
		t.Errorf("planted target changed: %q", got)
	}
}

func TestValidateDirRefusesSharedOrForeignDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0o770, 0o707, 0o777, 0o720} {
		t.Run(fmt.Sprintf("mode %#o", mode), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := ValidateDir(dir, true); !errors.Is(err, ErrInvalidDir) {
				t.Fatalf("err = %v", err)
			}
			if _, err := Search(dir, Query{User: "ab"}); !errors.Is(err, ErrInvalidDir) {
				t.Fatalf("search: err = %v", err)
			}
		})
	}
	t.Run("mode 0750 is fine", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateDir(dir, true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("another owner", func(t *testing.T) {
		orig := serverUID
		t.Cleanup(func() { serverUID = orig })
		serverUID = func() int { return os.Getuid() + 1 }
		if _, err := ValidateDir(t.TempDir(), true); !errors.Is(err, ErrInvalidDir) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestOpenTreeRefusesDirectorySwappedAfterValidation(t *testing.T) {
	base := t.TempDir()
	t.Run("another directory", func(t *testing.T) {
		dir := filepath.Join(base, "a")
		v := mustResolve(t, dir)
		if err := os.Rename(dir, filepath.Join(base, "a-moved")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := openTree(v, true); !errors.Is(err, ErrInvalidDir) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a symlink", func(t *testing.T) {
		dir := filepath.Join(base, "b")
		elsewhere := t.TempDir()
		v := mustResolve(t, dir)
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, dir); err != nil {
			t.Fatal(err)
		}
		if _, err := openTree(v, true); !errors.Is(err, ErrInvalidDir) {
			t.Fatalf("err = %v", err)
		}
		if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
			t.Errorf("wrote into the swapped-in directory: %v", ents)
		}
	})
}

func TestPresentBlobOfWrongSizeIsReplaced(t *testing.T) {
	e := newEnv(t)
	if _, err := e.runner.Run(context.Background(), e.dir, "ab"); err != nil {
		t.Fatal(err)
	}
	short := filepath.Join(e.dir, BlobPath(e.h["m2"]))
	if err := os.WriteFile(short, []byte("raw"), 0o600); err != nil { // truncated
		t.Fatal(err)
	}
	same := filepath.Join(e.dir, BlobPath(e.h["m3"]))
	if err := os.WriteFile(same, []byte("XXX three"), 0o600); err != nil { // same size, other bytes
		t.Fatal(err)
	}
	m, err := e.runner.Run(context.Background(), e.dir, "ab")
	if err != nil {
		t.Fatal(err)
	}
	if m.BlobsCopied != 1 {
		t.Fatalf("blobs_copied = %d, want 1 (only the wrong-size blob)", m.BlobsCopied)
	}
	if got, _ := os.ReadFile(short); string(got) != "raw two" {
		t.Errorf("wrong-size blob not replaced: %q", got)
	}
	// A same-size file is taken as present: the size check is not a hash
	// check, and restore must hash-verify every blob it reads.
	if got, _ := os.ReadFile(same); string(got) != "XXX three" {
		t.Errorf("same-size blob rewritten: %q", got)
	}
}

// --- 8. Search keeps only the newest hits ---------------------------------

func TestSearchKeepsNewestHitsAcrossMailboxes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bk")
	var buf bytes.Buffer
	kw, _ := NewKeyWriter(&buf)
	_ = kw.Write([]byte("/user/ab/profile"), mustMarshal(t, &bongov1.UserProfile{Email: "alice@example.com"}))
	// Records in an order unrelated to time; g7 is listed in two mailboxes,
	// g9 in none (an orphan, never a hit).
	order := []int{5, 2, 9, 0, 7, 3, 8, 1, 6, 4}
	for _, i := range order {
		g := fmt.Sprintf("g%d", i)
		subj := "keep"
		if i == 8 {
			subj = "drop"
		}
		_ = kw.Write([]byte("/user/ab/mail/"+g), mustMarshal(t, &bongov1.MailMeta{Guid: g, Subject: subj, From: "f", ReceivedAt: int64(100 + i)}))
	}
	for _, i := range order {
		if i == 9 {
			continue
		}
		g := fmt.Sprintf("g%d", i)
		_ = kw.Write([]byte(fmt.Sprintf("/user/ab/mailbox/INBOX/msg/%010d", i)), mustMarshal(t, &bongov1.MailboxMessage{MailGuid: g}))
		if i == 7 {
			_ = kw.Write([]byte("/user/ab/mailbox/Archive/msg/0000000001"), mustMarshal(t, &bongov1.MailboxMessage{MailGuid: g}))
		}
	}
	tr, err := openTree(mustResolve(t, dir), true)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, tr, "ab", "alice@example.com", buf.Bytes(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	_ = tr.Close()

	r, err := Search(dir, Query{User: "ab", Subject: "keep", Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range r.Items {
		got = append(got, h.GUID+"@"+h.Mailbox)
	}
	want := []string{"g7@Archive", "g7@INBOX", "g6@INBOX", "g5@INBOX"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("hits = %v, want %v", got, want)
	}
	// g0..g7 match (g7 twice), g8 is filtered out, g9 has no mailbox.
	if r.Matched != 9 || !r.Truncated {
		t.Errorf("matched = %d truncated = %v, want 9 true", r.Matched, r.Truncated)
	}
}
