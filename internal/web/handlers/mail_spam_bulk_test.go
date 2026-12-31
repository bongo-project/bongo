package handlers

import (
	"net/http"
	"testing"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// The bulk actions store the new score although the message has left the folder
// and UID the request named.
func TestBulkSpamUpdatesScore(t *testing.T) {
	e := newSpamEnv(t)
	score := func() float32 {
		t.Helper()
		raw, err := e.ps.Get([]byte("/user/user1/mail/" + e.guid))
		if err != nil {
			t.Fatal(err)
		}
		var meta bongov1.MailMeta
		if err := proto.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		return meta.SpamScore
	}
	if w := doBulkRequest(e.h, "user1", "INBOX", "spam", e.uid); w.Code != http.StatusOK {
		t.Fatalf("spam: %d %s", w.Code, w.Body)
	}
	if got := score(); got != 1 {
		t.Errorf("score after bulk spam = %v, want 1", got)
	}
	msgs, err := e.h.mailboxes.ListMessages("user1", "Junk")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("Junk: %v, %v", msgs, err)
	}
	if w := doBulkRequest(e.h, "user1", "Junk", "not-spam", msgs[0].Uid); w.Code != http.StatusOK {
		t.Fatalf("not-spam: %d %s", w.Code, w.Body)
	}
	if got := score(); got != 0 {
		t.Errorf("score after bulk not-spam = %v, want 0", got)
	}
}
