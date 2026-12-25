package imap

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/emersion/go-imap/v2"

	"github.com/bongo-project/bongo/internal/membudget"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func wantCode(t *testing.T, err error, code imap.ResponseCode) {
	t.Helper()
	var ie *imap.Error
	if !errors.As(err, &ie) || ie.Type != imap.StatusResponseTypeNo || ie.Code != code {
		t.Errorf("err = %v, want NO [%s]", err, code)
	}
}

func TestMailboxAndCopyLimits(t *testing.T) {
	e := newQuotaEnv(t, nil)
	if _, err := e.sess.Append("INBOX", newLiteral(quotaTestMsg), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sess.Select("INBOX", &imap.SelectOptions{}); err != nil {
		t.Fatal(err)
	}
	all := imap.SeqSet{}
	all.AddRange(1, 0)
	if _, err := e.sess.Copy(all, "INBOX"); err != nil {
		t.Fatalf("copy within the limit: %v", err)
	}
	// Three records now: the mailbox and two messages.
	e.mailboxs.SetLimits(1, 4)
	_, err := e.sess.Copy(all, "INBOX")
	wantCode(t, err, imap.ResponseCodeLimit)
	if n := e.messageCount(t); n != 2 {
		t.Errorf("%d messages after a refused copy, want 2", n)
	}
	wantCode(t, e.sess.Create("More", nil), imap.ResponseCodeLimit)
	wantCode(t, e.sess.List(nil, "", make([]string, maxListPatterns+1), nil), imap.ResponseCodeLimit)
}

// A user who already holds their share of memory waits, then is refused
// before anything is stored or read.
func TestMessageMemory(t *testing.T) {
	e := newQuotaEnv(t, nil)
	if _, err := e.sess.Append("INBOX", newLiteral(quotaTestMsg), nil); err != nil {
		t.Fatal(err)
	}
	msgs, err := e.mailboxs.ListMessages("u1", "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	blobs := e.blobFiles(t)
	synctest.Test(t, func(t *testing.T) {
		e.sess.memory = membudget.New(1000, 1000)
		e.sess.memory.TryAcquire("u1", 1000)
		_, err := e.sess.Append("INBOX", newLiteral(append([]byte("X: y\r\n"), quotaTestMsg...)), nil)
		wantCode(t, err, imap.ResponseCodeUnavailable)
		// Room for one byte is not room for a message.
		e.sess.memory.Release("u1", 1)
		_, err = e.sess.Append("INBOX", newLiteral(append([]byte("X: y\r\n"), quotaTestMsg...)), nil)
		wantCode(t, err, imap.ResponseCodeUnavailable)
		wantCode(t, e.sess.fetchMessage(nil, 1, msgs[0], &imap.FetchOptions{Envelope: true}), imap.ResponseCodeUnavailable)
	})
	if n := e.blobFiles(t); n != blobs {
		t.Errorf("%d blobs, want %d", n, blobs)
	}
	e.sess.memory = membudget.New(1000, 1000)
	if _, err := e.sess.Append("INBOX", newLiteral(quotaTestMsg), nil); err != nil {
		t.Error(err)
	}
	if e.sess.memory.Used() != 0 {
		t.Errorf("%d bytes still held", e.sess.memory.Used())
	}
}

func TestListChildrenAttribute(t *testing.T) {
	ms, ps := newPollTestStore(t, "INBOX")
	for _, name := range []string{"Work", "Work/2026", "Workshop"} {
		if err := ms.CreateMailbox(pollTestUser, name); err != nil {
			t.Fatal(err)
		}
	}
	c := dialRawIMAP(t, startPollTestServer(t, ms, ps))
	got := c.listing("LIST", "", "*")
	for name, want := range map[string]string{"INBOX": `\HasNoChildren`, "Work": `\HasChildren`, "Work/2026": `\HasNoChildren`, "Workshop": `\HasNoChildren`} {
		if !strings.Contains(fmt.Sprint(got[name]), want) {
			t.Errorf("%s = %v, want %s", name, got[name], want)
		}
	}
}

// The parts of one message come from one parse.
func TestMessageContentParsedOnce(t *testing.T) {
	c := &messageContent{raw: quotaTestMsg}
	first, err := c.envelope()
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := c.envelope(); again != first {
		t.Error("parsed twice")
	}
}

// RFC822.SIZE alone is answered from the record and needs no message.
func TestFetchSizeFromRecord(t *testing.T) {
	ms, c, _ := selectWithOneMessage(t, "INBOX")
	if _, err := ms.DeliverMessage(pollTestUser, "INBOX", &bongov1.MailMeta{Guid: "noblob",
		RawMessage: &bongov1.BlobRef{Hash: strings.Repeat("0", 64), Size: 123}}, 0); err != nil {
		t.Fatal(err)
	}
	w := c.Append("INBOX", int64(len(quotaTestMsg)), nil)
	if _, err := w.Write(quotaTestMsg); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := c.Noop().Wait(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		seq  uint32
		opts imap.FetchOptions
		want int64
	}{
		{2, imap.FetchOptions{RFC822Size: true}, 123},
		{3, imap.FetchOptions{RFC822Size: true}, int64(len(quotaTestMsg))},
		{3, imap.FetchOptions{RFC822Size: true, Envelope: true}, int64(len(quotaTestMsg))},
	} {
		seq := imap.SeqSet{}
		seq.AddNum(tc.seq)
		got, err := c.Fetch(seq, &tc.opts).Collect()
		if err != nil || len(got) != 1 {
			t.Fatalf("fetch %d: %v, %v", tc.seq, got, err)
		}
		if got[0].RFC822Size != tc.want {
			t.Errorf("size of %d = %d, want %d", tc.seq, got[0].RFC822Size, tc.want)
		}
	}
}
