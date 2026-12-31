package backup

import (
	"testing"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// TestRestoreUnsplitMessageWithAttachments covers the records of messages kept
// whole in one blob: delivery lists attachments without a hash, IMAP APPEND
// with one, and neither has a layout.
func TestRestoreUnsplitMessageWithAttachments(t *testing.T) {
	const raw = "Message-ID: <att@example.com>\r\nSubject: a\r\n\r\nwhole raw message\r\n"
	for _, tc := range []struct {
		name     string
		withHash bool
		size     int64 // recorded
		want     int64
	}{
		{"delivered: no hash", false, 16, 16},
		{"appended: own blob", true, 99, 16},
		{"forged size without a hash", false, 1 << 40, int64(len(raw))},
		{"negative size without a hash", false, -5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newREnv(t)
			h, err := e.blobs.Put([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			att := &bongov1.BlobRef{Size: tc.size, Filename: "a.txt"}
			if tc.withHash {
				if att.Hash, err = e.blobs.Put([]byte("attachment bytes")); err != nil {
					t.Fatal(err)
				}
			}
			meta := &bongov1.MailMeta{Guid: e.guid(700), MessageId: "<att@example.com>",
				RawMessage:  &bongov1.BlobRef{Hash: h, Size: int64(len(raw)), ContentType: "message/rfc822"},
				Attachments: []*bongov1.BlobRef{att}}
			if _, err := e.ms.DeliverMessage(rUser, "INBOX", meta, 0); err != nil {
				t.Fatal(err)
			}
			e.backup(t)
			e.wipe(t)
			res, err := e.restore(t, RestoreRequest{Mailbox: "INBOX"})
			if err != nil || res.Mailboxes[0].Restored != 1 || res.Mailboxes[0].SkippedCorrupt != 0 {
				t.Fatalf("not restored: %+v, %v", res, err)
			}
			msgs, err := e.ms.ListMessages(rUser, res.Mailboxes[0].Target)
			if err != nil || len(msgs) != 1 {
				t.Fatalf("ListMessages: %d, %v", len(msgs), err)
			}
			val, err := e.ps.Get([]byte("/user/" + rUser + "/mail/" + msgs[0].MailGuid))
			if err != nil {
				t.Fatal(err)
			}
			var got bongov1.MailMeta
			if err := proto.Unmarshal(val, &got); err != nil {
				t.Fatal(err)
			}
			if len(got.Attachments) != 1 || got.Attachments[0].Filename != "a.txt" || got.Attachments[0].Size != tc.want {
				t.Errorf("attachments = %v, want one of %d bytes", got.Attachments, tc.want)
			}
		})
	}
}

// A layout may only point at an attachment whose blob was verified.
func TestSealMetaRefusesLayoutOverHashlessAttachment(t *testing.T) {
	const skel = "aa"
	meta := &bongov1.MailMeta{
		RawMessage:  &bongov1.BlobRef{Hash: skel},
		Attachments: []*bongov1.BlobRef{{Size: 5}},
		Layout: []*bongov1.MessageSegment{
			{Kind: bongov1.MessageSegment_LITERAL, Length: 10},
			{Kind: bongov1.MessageSegment_ATTACHMENT, AttachmentIndex: 0},
		},
	}
	if (&Restorer{}).sealMeta(meta, map[string]int64{skel: 10}) {
		t.Error("a layout over an attachment without a blob was accepted")
	}
}
