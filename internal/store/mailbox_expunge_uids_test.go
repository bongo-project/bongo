package store

import (
	"encoding/json"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestExpungeUIDsRemovesOnlyListed(t *testing.T) {
	ms := newMailboxTestEnv(t)
	const user = "u1"
	if err := ms.CreateMailbox(user, "INBOX"); err != nil {
		t.Fatal(err)
	}
	var uids []uint32
	for _, g := range []string{"g1", "g2", "g3", "g4"} {
		uid, err := ms.AppendMessage(user, "INBOX", g, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		uids = append(uids, uid)
	}
	// g2 is flagged deleted by the user and is not listed: it must stay.
	if err := ms.AddFlags(user, "INBOX", uids[1], FlagDeleted); err != nil {
		t.Fatal(err)
	}
	if err := ms.ExpungeUIDs(user, "INBOX", []uint32{uids[0], uids[2], 999}); err != nil {
		t.Fatal(err)
	}
	msgs, err := ms.ListMessages(user, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range msgs {
		got[m.MailGuid] = true
	}
	if len(got) != 2 || !got["g2"] || !got["g4"] {
		t.Fatalf("remaining = %v, want g2 and g4", got)
	}
}

func TestExpungeUIDsBounds(t *testing.T) {
	ms := newMailboxTestEnv(t)
	if err := ms.ExpungeUIDs("u1", "INBOX", nil); err != nil {
		t.Fatalf("empty list: %v", err)
	}
	if err := ms.ExpungeUIDs("u1", "INBOX", make([]uint32, MaxExpungeUIDs+1)); err == nil {
		t.Fatal("over the cap was accepted")
	}
}

func TestExpungeWithoutListStillUsesDeletedFlag(t *testing.T) {
	ms := newMailboxTestEnv(t)
	if err := ms.CreateMailbox("u1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	u1, err := ms.AppendMessage("u1", "INBOX", "g1", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.AddFlags("u1", "INBOX", u1, FlagDeleted); err != nil {
		t.Fatal(err)
	}
	_, _ = ms.AppendMessage("u1", "INBOX", "g2", 0, 2)
	got, err := ms.Expunge("u1", "INBOX")
	if err != nil || len(got) != 1 || got[0] != u1 {
		t.Fatalf("Expunge = %v, %v", got, err)
	}
}

// TestExpungeFlagKeyIgnoresBody pins that the flag-based expunge key ignores
// a uid list, as earlier binaries do: a body there must not change what a new
// node removes, or a mixed cluster would diverge.
func TestExpungeFlagKeyIgnoresBody(t *testing.T) {
	ms := newMailboxTestEnv(t)
	if err := ms.CreateMailbox("u1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	u1, _ := ms.AppendMessage("u1", "INBOX", "g1", 0, 1)
	u2, _ := ms.AppendMessage("u1", "INBOX", "g2", 0, 2)
	if err := ms.AddFlags("u1", "INBOX", u1, FlagDeleted); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(mailboxExpungePayload{UIDs: []uint32{u2}})
	res, err := ApplyMailboxCommand(ms.store, &bongov1.RaftCommand{
		Op: bongov1.Op_OP_PUT, Key: mailboxExpungeKey("u1", "INBOX"), Value: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Expunged) != 1 || res.Expunged[0].UID != u1 {
		t.Fatalf("expunged %v, want only the \\Deleted uid %d", res.Expunged, u1)
	}
}

// TestExpungeUIDsKeyNeedsBody pins that the by-uid key never falls back to the
// flag rule.
func TestExpungeUIDsKeyNeedsBody(t *testing.T) {
	ms := newMailboxTestEnv(t)
	if err := ms.CreateMailbox("u1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	u1, _ := ms.AppendMessage("u1", "INBOX", "g1", 0, 1)
	if err := ms.AddFlags("u1", "INBOX", u1, FlagDeleted); err != nil {
		t.Fatal(err)
	}
	for _, v := range [][]byte{nil, []byte("not json")} {
		if _, err := ApplyMailboxCommand(ms.store, &bongov1.RaftCommand{
			Op: bongov1.Op_OP_PUT, Key: mailboxExpungeUIDsKey("u1", "INBOX"), Value: v,
		}); err == nil {
			t.Errorf("body %q accepted", v)
		}
	}
	if !IsMailboxSyntheticCommand(mailboxExpungeUIDsKey("u1", "INBOX")) {
		t.Error("by-uid key is not dispatched as a mailbox command")
	}
	msgs, _ := ms.ListMessages("u1", "INBOX")
	if len(msgs) != 1 {
		t.Fatalf("%d messages left, want 1", len(msgs))
	}
}
