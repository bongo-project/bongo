package main

import (
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestClassifyPebbleKey(t *testing.T) {
	tests := []struct {
		key  string
		want string
	}{
		{"/user/u1/mail/g1", pkMail},
		{"/user/u1/mailbox/INBOX/msg/0000000001", pkMailboxMsg},
		{"/user/u1/mailbox/INBOX/meta", pkMailboxMeta},
		{"/user/u1/mailbox/a/msg/b/meta", pkMailboxMsg},
		{"/user/u1/mailboxid/abc", pkMailboxMeta},
		{"/user/u1/profile", pkProfile},
		{"/user/u1/preferences", pkPreferences},
		{"/user/u1/tag/work", pkUserOther},
		{"/user/u1", pkUserOther},
		{"/system/address/a@b.test", pkSystemAddress},
		{"/system/alias/x", pkSystemOther},
		{"_raft/log/0000000001", pkRaft},
		{"/acl/calendar/x", pkOther},
	}
	for _, tt := range tests {
		if got := classifyPebbleKey([]byte(tt.key)); got != tt.want {
			t.Errorf("classifyPebbleKey(%q) = %q, want %q", tt.key, got, tt.want)
		}
	}
}

// TestScanPebbleSumsAndBlobKinds writes keys to a scratch store and checks the
// per-class sums, which are key plus value bytes, and the blob kinds.
func TestScanPebbleSumsAndBlobKinds(t *testing.T) {
	ps, err := store.NewPebbleStore(filepath.Join(t.TempDir(), "pebble"))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	meta, err := proto.Marshal(&bongov1.MailMeta{
		RawMessage:  &bongov1.BlobRef{Hash: "aaaa"},
		Attachments: []*bongov1.BlobRef{{Hash: "bbbb"}, {Hash: "aaaa"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string][]byte{
		"/user/u1/mail/g1":                    meta,
		"/user/u1/mailbox/INBOX/msg/0000001":  []byte("12345"),
		"/user/u1/mailbox/INBOX/meta":         []byte("123"),
		"/user/u1/profile":                    []byte("1234567890"),
		"/system/address/a@bongo.test":        []byte("xy"),
		"/system/domain/bongo.test":           []byte("z"),
		"/user/u1/mail/g1/extra/not-a-record": []byte("ignored by the blob scan"),
	}
	want := map[string]*keySum{}
	for k, v := range entries {
		if err := ps.Set([]byte(k), v); err != nil {
			t.Fatal(err)
		}
		cls := classifyPebbleKey([]byte(k))
		s := want[cls]
		if s == nil {
			s = &keySum{}
			want[cls] = s
		}
		s.Keys++
		s.KeyBytes += int64(len(k))
		s.ValueBytes += int64(len(v))
	}
	kinds := blobKinds{}
	got, err := scanPebble(ps.DB(), func(m *bongov1.MailMeta) { kinds.noteMail(m) })
	if err != nil {
		t.Fatal(err)
	}
	var total keySum
	for cls, w := range want {
		if g := got.Classes[cls]; g == nil || *g != *w {
			t.Errorf("%s = %+v, want %+v", cls, g, w)
		}
		total.Keys += w.Keys
		total.KeyBytes += w.KeyBytes
		total.ValueBytes += w.ValueBytes
	}
	if got.Total != total || got.Total.Bytes() != total.KeyBytes+total.ValueBytes {
		t.Errorf("total = %+v, want %+v", got.Total, total)
	}
	if kinds.kindOf("aaaa") != blobKindMessage || kinds.kindOf("bbbb") != blobKindAttach || kinds.kindOf("zzzz") != blobKindOrphaned {
		t.Errorf("kinds = %v", kinds)
	}
	if len(kinds) != 2 {
		t.Errorf("the nested key must not be read as a mail record: %v", kinds)
	}
}
