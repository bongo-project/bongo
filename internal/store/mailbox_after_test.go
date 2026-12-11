package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func uidsOf(msgs []*bongov1.MailboxMessage) []uint32 {
	uids := make([]uint32, len(msgs))
	for i, m := range msgs {
		uids[i] = m.Uid
	}
	return uids
}

// TestListMessagesAfter pins the range scan IMAP IDLE uses to pick up new mail
// without re-reading the whole mailbox. The keys carry a zero-padded UID, so
// the scan's order is numeric; the boundaries at 9/10 and 99/100 are where an
// unpadded encoding would sort lexically and return the wrong set.
func TestListMessagesAfter(t *testing.T) {
	ms := newMailboxTestEnv(t)
	const user = "user1"
	if err := ms.CreateMailbox(user, "INBOX"); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	const total = 105
	for i := range total {
		if _, err := ms.DeliverMessage(user, "INBOX", &bongov1.MailMeta{
			Guid:       fmt.Sprintf("guid-%d", i+1),
			ReceivedAt: time.Now().Unix(),
		}, 0); err != nil {
			t.Fatalf("DeliverMessage %d: %v", i+1, err)
		}
	}

	rangeUIDs := func(from, to uint32) []uint32 {
		var out []uint32
		for u := from; u <= to; u++ {
			out = append(out, u)
		}
		return out
	}

	tests := []struct {
		name  string
		after uint32
		want  []uint32
	}{
		{"from zero is everything", 0, rangeUIDs(1, total)},
		{"single digit to two digits", 9, rangeUIDs(10, total)},
		{"just below the boundary", 8, rangeUIDs(9, total)},
		{"two digits to three digits", 99, rangeUIDs(100, total)},
		{"inside three digits", 101, rangeUIDs(102, total)},
		{"last one", total - 1, []uint32{total}},
		{"none after the last", total, nil},
		{"none far beyond", 1_000_000, nil},
		{"none at the top of the range", ^uint32(0), nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ms.ListMessagesAfter(user, "INBOX", tc.after)
			if err != nil {
				t.Fatalf("ListMessagesAfter(%d): %v", tc.after, err)
			}
			if gotUIDs := uidsOf(got); !slices.Equal(gotUIDs, tc.want) {
				t.Fatalf("ListMessagesAfter(%d) = %v, want %v", tc.after, gotUIDs, tc.want)
			}
		})
	}

	// It must agree with the full listing on every suffix, field for field.
	all, err := ms.ListMessages(user, "INBOX")
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	tail, err := ms.ListMessagesAfter(user, "INBOX", all[49].Uid)
	if err != nil {
		t.Fatalf("ListMessagesAfter: %v", err)
	}
	if len(tail) != len(all)-50 {
		t.Fatalf("tail has %d messages, want %d", len(tail), len(all)-50)
	}
	for i, m := range tail {
		if m.Uid != all[50+i].Uid || m.MailGuid != all[50+i].MailGuid {
			t.Fatalf("tail[%d] = uid %d guid %q, want uid %d guid %q",
				i, m.Uid, m.MailGuid, all[50+i].Uid, all[50+i].MailGuid)
		}
	}
}

func TestListMessagesAfterEmptyMailbox(t *testing.T) {
	ms := newMailboxTestEnv(t)
	if err := ms.CreateMailbox("user1", "INBOX"); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	got, err := ms.ListMessagesAfter("user1", "INBOX", 0)
	if err != nil {
		t.Fatalf("ListMessagesAfter: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListMessagesAfter on an empty mailbox = %v, want none", uidsOf(got))
	}
}

// TestListMessagesAfterSkipsChildMailboxKeys covers a child whose name ends in
// "msg": its meta and message keys sit under the parent's message prefix and
// sort after every UID key, so a range scan to the end of the prefix meets
// them. They are not the parent's messages.
func TestListMessagesAfterSkipsChildMailboxKeys(t *testing.T) {
	ms := newMailboxTestEnv(t)
	const user = "user1"
	for _, name := range []string{"INBOX", "INBOX/msg"} {
		if err := ms.CreateMailbox(user, name); err != nil {
			t.Fatalf("CreateMailbox(%q): %v", name, err)
		}
	}
	for _, d := range []struct{ mailbox, guid string }{
		{"INBOX", "parent-1"},
		{"INBOX/msg", "child-1"},
		{"INBOX", "parent-2"},
	} {
		if _, err := ms.DeliverMessage(user, d.mailbox, &bongov1.MailMeta{Guid: d.guid, ReceivedAt: time.Now().Unix()}, 0); err != nil {
			t.Fatalf("DeliverMessage(%q): %v", d.guid, err)
		}
	}

	got, err := ms.ListMessagesAfter(user, "INBOX", 0)
	if err != nil {
		t.Fatalf("ListMessagesAfter: %v", err)
	}
	var guids []string
	for _, m := range got {
		guids = append(guids, m.MailGuid)
	}
	if want := []string{"parent-1", "parent-2"}; !slices.Equal(guids, want) {
		t.Fatalf("ListMessagesAfter(INBOX, 0) guids = %v, want %v", guids, want)
	}
}
