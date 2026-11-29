package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// logTo points the env's logger at a buffer and returns it.
func (e *rEnv) logTo() *bytes.Buffer {
	var buf bytes.Buffer
	e.runner.Logger = slog.New(slog.NewTextHandler(&buf, nil))
	return &buf
}

func tagKeyPrefix() string { return "/user/" + rUser + "/tag/" }

// tagBackupEnv backs up an account with one tag "work" on one message, then
// wipes the folders and the tag definition, so a whole-account restore has
// a tag to create.
func tagBackupEnv(t *testing.T) *rEnv {
	t.Helper()
	e := newREnv(t)
	if _, err := e.tags.CreateTag(rUser, "work"); err != nil {
		t.Fatal(err)
	}
	e.deliver(t, "INBOX", 0, "work")
	e.backup(t)
	e.wipe(t)
	if err := e.ps.Delete([]byte(tagKeyPrefix() + "work")); err != nil {
		t.Fatal(err)
	}
	return e
}

// TestRestoreTagWriteFailureStops: a Raft failure creating a tag definition
// is not swallowed as if it were the cap; the restore stops before any
// message is written.
func TestRestoreTagWriteFailureStops(t *testing.T) {
	e := tagBackupEnv(t)
	boom := errors.New("raft: leadership lost")
	e.app.hook = func(cmd *bongov1.RaftCommand) error {
		if strings.HasPrefix(string(cmd.Key), tagKeyPrefix()) {
			return boom
		}
		return nil
	}
	res, err := e.restore(t, RestoreRequest{})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the tag write failure", err)
	}
	if res == nil || res.Complete || res.TagsCreated != 0 {
		t.Fatalf("result = %+v", res)
	}
	if n := len(e.messages(t, "INBOX")); n != 0 {
		t.Errorf("%d messages written after a failed tag write", n)
	}
}

// TestRestoreTagColourFailureStops: the colour update's error is not
// discarded either.
func TestRestoreTagColourFailureStops(t *testing.T) {
	e := tagBackupEnv(t)
	boom := errors.New("raft: timeout")
	puts := 0
	e.app.hook = func(cmd *bongov1.RaftCommand) error {
		if strings.HasPrefix(string(cmd.Key), tagKeyPrefix()) {
			if puts++; puts == 2 { // CreateTag, then UpdateTagColour
				return boom
			}
		}
		return nil
	}
	res, err := e.restore(t, RestoreRequest{})
	if !errors.Is(err, boom) || res == nil || res.Complete || res.TagsCreated != 1 {
		t.Fatalf("restore = %+v, %v; want the colour failure after one tag", res, err)
	}
}

// TestRestoreTagCapIsLoggedNotFatal: a definition over the per-user cap is
// skipped, the restore completes, and the WARN carries the user id and a
// count but never the tag name.
func TestRestoreTagCapIsLoggedNotFatal(t *testing.T) {
	e := tagBackupEnv(t)
	for i := range store.MaxTagsPerUser {
		if _, err := e.tags.CreateTag(rUser, fmt.Sprintf("filler-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	buf := e.logTo()
	res, err := e.restore(t, RestoreRequest{})
	if err != nil || !res.Complete || res.TagsCreated != 0 {
		t.Fatalf("restore = %+v, %v", res, err)
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "user_id="+rUser) || !strings.Contains(out, "count=1") {
		t.Errorf("no WARN with user id and count: %s", out)
	}
	if strings.Contains(out, "work") {
		t.Errorf("log names the tag: %s", out)
	}
}

// TestRestoreTagExistingRaceIsNotAFailure: a tag created between the
// restore's read and its create (store.ErrTagExists) is left alone.
func TestRestoreTagExistingRaceIsNotAFailure(t *testing.T) {
	e := tagBackupEnv(t)
	e.rs.Tags = racingTags{TagStore: e.tags}
	res, err := e.restore(t, RestoreRequest{})
	if err != nil || !res.Complete || res.TagsCreated != 0 {
		t.Fatalf("restore = %+v, %v", res, err)
	}
}

// racingTags answers every GetTag with not found and creates the tag before
// passing CreateTag on, so CreateTag meets an existing tag.
type racingTags struct{ *store.TagStore }

func (r racingTags) GetTag(string, string) (*bongov1.TagMeta, error) { return nil, store.ErrNotFound }

func (r racingTags) CreateTag(userID, name string) (*bongov1.TagMeta, error) {
	_, _ = r.TagStore.CreateTag(userID, name)
	return r.TagStore.CreateTag(userID, name)
}

// countingPutter records how often each blob is put into the store.
type countingPutter struct {
	inner BlobPutter
	mu    sync.Mutex
	puts  map[string]int
}

func (c *countingPutter) PutReader(r io.Reader) (string, int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return "", 0, err
	}
	sum := sha256.Sum256(b)
	c.mu.Lock()
	c.puts[hex.EncodeToString(sum[:])]++
	c.mu.Unlock()
	return c.inner.PutReader(bytes.NewReader(b))
}

// TestRestoreRePutsBlobOfSkippedMessage: a blob verified and put for a
// message that is then skipped (its other blob is missing) stays
// unreferenced, so a later message using it puts it again (refreshing its
// mtime for the GC); once a delivered message references a blob, later
// messages do not put it again.
func TestRestoreRePutsBlobOfSkippedMessage(t *testing.T) {
	e := newREnv(t)
	skel := "Message-ID: <shared@example.com>\r\n\r\nshared body\r\n"
	att := "attachment bytes that the backup will lose"
	x, err := e.blobs.Put([]byte(skel))
	if err != nil {
		t.Fatal(err)
	}
	y, err := e.blobs.Put([]byte(att))
	if err != nil {
		t.Fatal(err)
	}
	// A (uid 1): skeleton x plus attachment y. B and C (uids 2, 3): x alone.
	a := &bongov1.MailMeta{Guid: e.guid(1), MessageId: "<a@example.com>",
		RawMessage:  &bongov1.BlobRef{Hash: x, Size: int64(len(skel))},
		Attachments: []*bongov1.BlobRef{{Hash: y, Size: int64(len(att))}},
		Layout: []*bongov1.MessageSegment{
			{Kind: bongov1.MessageSegment_LITERAL, Length: int64(len(skel))},
			{Kind: bongov1.MessageSegment_ATTACHMENT, AttachmentIndex: 0},
		}}
	for _, m := range []*bongov1.MailMeta{
		a,
		{Guid: e.guid(2), MessageId: "<b@example.com>", RawMessage: &bongov1.BlobRef{Hash: x, Size: int64(len(skel))}},
		{Guid: e.guid(3), MessageId: "<c@example.com>", RawMessage: &bongov1.BlobRef{Hash: x, Size: int64(len(skel))}},
	} {
		if _, err := e.ms.DeliverMessage(rUser, "INBOX", m, 0); err != nil {
			t.Fatal(err)
		}
	}
	e.backup(t)
	if err := os.Remove(filepath.Join(e.dir, BlobPath(y))); err != nil {
		t.Fatal(err)
	}
	cp := &countingPutter{inner: e.blobs, puts: map[string]int{}}
	e.rs.Blobs = cp

	res, err := e.restore(t, RestoreRequest{Mailbox: "INBOX"})
	if err != nil || !res.Complete {
		t.Fatalf("restore = %+v, %v", res, err)
	}
	if got := boxRes(res, "INBOX"); got.Restored != 2 || got.SkippedNoBody != 1 {
		t.Fatalf("INBOX = %+v, want 2 restored and 1 without body", got)
	}
	// A puts x then finds y missing; B must put x again; C reuses B's.
	if cp.puts[x] != 2 {
		t.Errorf("blob x put %d times, want 2 (again after the skipped message, not again after a delivery)", cp.puts[x])
	}
}

// TestRestoredTags: the tag list of a restored message is rebuilt from the
// untrusted record: undefined, invalid and duplicate names dropped, at most
// MaxTagsPerMessage kept in their stored order.
func TestRestoredTags(t *testing.T) {
	live := func(n string) bool { return n != "gone" }
	many := make([]string, 0, store.MaxTagsPerMessage+5)
	for i := range store.MaxTagsPerMessage + 5 {
		many = append(many, fmt.Sprintf("t%02d", i))
	}
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"none", nil, nil},
		{"keeps order", []string{"b", "a"}, []string{"b", "a"}},
		{"drops undefined", []string{"a", "gone", "b"}, []string{"a", "b"}},
		{"drops invalid", []string{"a", "Bad Name", "../x"}, []string{"a"}},
		{"dedupes", []string{"a", "b", "a", "b"}, []string{"a", "b"}},
		{"caps", many, many[:store.MaxTagsPerMessage]},
		{"caps after dedupe", append([]string{"t00", "t00", "t00"}, many...), many[:store.MaxTagsPerMessage]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := restoredTags(tt.in, live); !slices.Equal(got, tt.want) {
				t.Errorf("restoredTags(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// TestRestoreCapsForgedTagList: a key file carrying a message with duplicate
// tags and more than MaxTagsPerMessage restores it with a deduplicated list
// at the cap.
func TestRestoreCapsForgedTagList(t *testing.T) {
	e := newREnv(t)
	var tags []string
	for i := range store.MaxTagsPerMessage + 5 {
		name := fmt.Sprintf("t%02d", i)
		if _, err := e.tags.CreateTag(rUser, name); err != nil {
			t.Fatal(err)
		}
		tags = append(tags, name, name)
	}
	e.deliver(t, "INBOX", 0, tags...)
	e.backup(t)
	e.wipe(t)
	res, err := e.restore(t, RestoreRequest{Mailbox: "INBOX"})
	if err != nil || boxRes(res, "INBOX").Restored != 1 {
		t.Fatalf("restore = %+v, %v", res, err)
	}
	msgs, err := e.ms.ListMessages(rUser, boxRes(res, "INBOX").Target)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("restored folder: %v, %v", msgs, err)
	}
	raw, err := e.ps.Get([]byte("/user/" + rUser + "/mail/" + msgs[0].MailGuid))
	if err != nil {
		t.Fatal(err)
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	want := slices.Compact(slices.Clone(tags))[:store.MaxTagsPerMessage]
	if !slices.Equal(meta.Tags, want) {
		t.Errorf("tags = %v, want %v", meta.Tags, want)
	}
}

func TestValidGUID(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{strings.Repeat("a1", 16), true},               // DerivedGUID, cross-owner COPY
		{"0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0", true}, // uuid.String
		{"1732000000123456789-abcdef01", true},         // IMAP APPEND
		{"draft-1732000000123456789-abcdef01", true},   // web draft
		{"import-1-00000000", true},                    // web mbox import
		{"welcome-1732000000123456789-abcdef01", true}, // welcome message
		{"", false},                                        // empty
		{strings.Repeat("A1", 16), false},                  // upper-case hex
		{strings.Repeat("a", 31), false},                   // short hex
		{"0F1E2D3C-4B5A-6978-8796-A5B4C3D2E1F0", false},    // upper-case UUID
		{"0f1e2d3c4b5a-6978-8796-a5b4c3d2e1f0-", false},    // hyphens misplaced
		{"12345678901234567890-abcdef01", false},           // 20 digits
		{"1732-abcdef0", false},                            // 7 hex
		{"1732-ABCDEF01", false},                           // upper-case hex
		{"draft-abc-abcdef01", false},                      // not digits
		{"other-1-abcdef01", false},                        // unknown prefix
		{"draft-draft-1-abcdef01", false},                  // prefix twice
		{"g1", false},                                      // test-only shape
		{"../x", false},                                    // path
		{"1732-abcdef01/x", false},                         // trailing segment
		{strings.Repeat("a", 64), false},                   // old upper bound
		{"00000000-0000-0000-0000-00000000000\x00", false}, // control byte
		{"1732-abcdef01\n", false},                         // newline
		{"١٢-abcdef01", false},                             // non-ASCII digits
		{strings.Repeat("a1", 16) + "-", false},            // hex with suffix
		{"00000000-0000-0000-0000-000000000001", true},     // the tests' shape
		{"import-1732000000123456789-abcdef01", true},      // import, full stamp
		{"welcome-1-abcdef01", true},                       // welcome, short stamp
		{"draft--abcdef01", false},                         // empty stamp
		{"-abcdef01", false},                               // empty stamp, no prefix
		{"1732-", false},                                   // empty hash
		{"1732", false},                                    // no hash
		{"1732-abcdef01-abcdef01", false},                  // two hashes
		{"00000000-0000-0000-0000-0000000000011", false},   // 37 characters
	}
	for _, tt := range tests {
		if got := validGUID(tt.in); got != tt.want {
			t.Errorf("validGUID(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// TestRestoreCountsMalformedGUIDAsCorrupt: a folder entry whose GUID has no
// server shape is counted corrupt (never dropped silently), and in replace
// mode the live message with that GUID is kept, not expunged.
func TestRestoreCountsMalformedGUIDAsCorrupt(t *testing.T) {
	for _, mode := range []string{ModeRestored, ModeReplace} {
		t.Run(mode, func(t *testing.T) {
			e := newREnv(t)
			e.deliver(t, "INBOX", 0)
			h, err := e.blobs.Put([]byte("Message-ID: <odd@example.com>\r\n\r\nodd\r\n"))
			if err != nil {
				t.Fatal(err)
			}
			odd := &bongov1.MailMeta{Guid: "odd_guid", MessageId: "<odd@example.com>", RawMessage: &bongov1.BlobRef{Hash: h}}
			if _, err := e.ms.DeliverMessage(rUser, "INBOX", odd, 0); err != nil {
				t.Fatal(err)
			}
			e.backup(t)
			res, err := e.restore(t, RestoreRequest{Mailbox: "INBOX", Mode: mode})
			if err != nil || !res.Complete {
				t.Fatalf("restore = %+v, %v", res, err)
			}
			got := boxRes(res, "INBOX")
			if got.SkippedCorrupt != 1 || got.Expunged != 0 {
				t.Errorf("INBOX = %+v, want 1 corrupt and nothing expunged", got)
			}
			if mode == ModeReplace {
				if _, ok := e.messages(t, "INBOX")["odd_guid"]; !ok {
					t.Error("replace expunged the live message with the malformed GUID")
				}
			}
		})
	}
}

func TestErrorClass(t *testing.T) {
	leak := "/user/secret@example.com/mail/x"
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"canceled", fmt.Errorf("at %s: %w", leak, context.Canceled), "canceled"},
		{"deadline", fmt.Errorf("at %s: %w", leak, context.DeadlineExceeded), "deadline_exceeded"},
		{"low disk", fmt.Errorf("copying: %w", ErrLowDisk), "low_disk"},
		{"path error with errno", fmt.Errorf("%s: %w", leak, &fs.PathError{Op: "open", Path: leak, Err: syscall.ENOSPC}),
			"fs_open:" + syscall.ENOSPC.Error()},
		{"path error", &fs.PathError{Op: "stat", Path: leak, Err: errors.New("x")}, "fs_stat"},
		{"errno", fmt.Errorf("%s: %w", leak, syscall.EIO), "errno:" + syscall.EIO.Error()},
		{"plain", fmt.Errorf("decoding %s: %w", leak, errors.New("boom")), "*errors.errorString"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ErrorClass(tt.err); got != tt.want {
				t.Errorf("ErrorClass = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRestoreStopLogUsesErrorClass: the restore's own "stopped" line uses
// the one ErrorClass (filesystem op and errno), not a second classifier.
func TestRestoreStopLogUsesErrorClass(t *testing.T) {
	e := newREnv(t)
	e.deliver(t, "INBOX", 0)
	e.deliver(t, "INBOX", 0)
	e.backup(t)
	stop := fmt.Errorf("blob /bk/secret: %w", &fs.PathError{Op: "open", Path: "/bk/secret", Err: syscall.ENOSPC})
	e.rs.afterDeliver = func(int) error { return stop }
	buf := e.logTo()
	res, err := e.restore(t, RestoreRequest{})
	if !errors.Is(err, syscall.ENOSPC) || res == nil || res.Complete {
		t.Fatalf("restore = %+v, %v", res, err)
	}
	out := buf.String()
	want := `error_class="fs_open:` + syscall.ENOSPC.Error() + `"`
	if !strings.Contains(out, want) {
		t.Errorf("log %q lacks %s", out, want)
	}
	if strings.Contains(out, "secret") {
		t.Errorf("log carries error text: %s", out)
	}
}
