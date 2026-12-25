package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func newMailLimitsHandler(t *testing.T) (*MailHandler, *store.MailboxStore) {
	t.Helper()
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	bs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	boxes := store.NewMailboxStore(ps, &directApplierTags{ps: ps})
	for _, name := range []string{"INBOX", "Archive"} {
		if err := boxes.CreateMailbox("u1", name); err != nil {
			t.Fatal(err)
		}
	}
	h := NewMailHandler(ps, bs, boxes, discardLogger())
	h.SetThreadStore(store.NewThreadStore(ps, boxes))
	return h, boxes
}

type countdownGate struct{ left int }

func (g *countdownGate) Low() bool { g.left--; return g.left < 0 }

type countdownQuota struct{ left int }

func (q *countdownQuota) RecipientWouldExceedQuota(string, int64) (bool, error) {
	q.left--
	return q.left < 0, nil
}

func TestImportMboxStops(t *testing.T) {
	var mbox strings.Builder
	for i := range 250 {
		fmt.Fprintf(&mbox, "From a@x Mon Jan  1 00:00:00 2024\nSubject: %d\n\nbody\n\n", i)
	}
	tests := []struct {
		name    string
		setup   func(h *MailHandler)
		want    int
		message string
	}{
		{"all of it", func(*MailHandler) {}, 250, ""},
		{"limit", func(h *MailHandler) { h.importLimit = 30 }, 30, "import.stoppedLimit"},
		{"disk full on the way", func(h *MailHandler) { h.SetStorageGate(&countdownGate{2}) }, 200, "import.stoppedStorage"},
		// The first quota check is the one before the import.
		{"quota used up on the way", func(h *MailHandler) { h.SetQuotaChecker(&countdownQuota{2}) }, 100, "import.stoppedQuota"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, boxes := newMailLimitsHandler(t)
			tc.setup(h)
			req := withUserContext(uploadReq(t, "/import", "mbox", []byte(mbox.String()), map[string]string{"mailbox": "INBOX"}), "u1", "u1@x")
			w := httptest.NewRecorder()
			h.ImportMbox(w, req)
			msgs, err := boxes.ListMessages("u1", "INBOX")
			if err != nil || w.Code != http.StatusOK || len(msgs) != tc.want {
				t.Fatalf("%d, %d messages, want %d (%v)", w.Code, len(msgs), tc.want, err)
			}
			if tc.message != "" && !strings.Contains(w.Body.String(), i18n.T("en", tc.message)) {
				t.Errorf("page does not say %s", tc.message)
			}
			if tc.message == "" && strings.Contains(w.Body.String(), `role="alert"`) {
				t.Error("page reports a stop")
			}
		})
	}
}

func TestImportMboxOneAtATime(t *testing.T) {
	h, _ := newMailLimitsHandler(t)
	post := func(user string) int {
		req := withUserContext(uploadReq(t, "/import", "mbox", []byte("From a@x x\nSubject: s\n\nb\n"), nil), user, user+"@x")
		w := httptest.NewRecorder()
		h.ImportMbox(w, req)
		return w.Code
	}
	h.importing.Store("u1", true)
	if code := post("u1"); code != http.StatusConflict {
		t.Errorf("second import = %d, want 409", code)
	}
	if code := post("u2"); code != http.StatusOK {
		t.Errorf("another user = %d", code)
	}
	h.importing.Delete("u1")
	for range 2 {
		if code := post("u1"); code != http.StatusOK {
			t.Errorf("import after the first ended = %d", code)
		}
	}
}

// A long thread shows its newest messages and says how many it left out.
func TestThreadShowsNewestMessages(t *testing.T) {
	h, boxes := newMailLimitsHandler(t)
	total := maxThreadShown + 6
	for i := range total {
		meta := &bongov1.MailMeta{Guid: fmt.Sprintf("m%03d", i), MessageId: fmt.Sprintf("<%d@x>", i), Subject: "s", ReceivedAt: int64(1000 + i)}
		if i > 0 {
			meta.InReplyTo = "<0@x>"
		}
		if _, err := boxes.DeliverMessage("u1", []string{"INBOX", "Archive"}[i%2], meta, 0); err != nil {
			t.Fatal(err)
		}
	}
	details, more := h.loadThreadMessageDetails("u1", "m000", "INBOX")
	if len(details) != maxThreadShown || more != 5 {
		t.Fatalf("%d shown, %d more; want %d and 5", len(details), more, maxThreadShown)
	}
	// 5 of the 105 others are left out, the oldest, and the order is kept.
	if first, last := details[0], details[len(details)-1]; first.Mailbox != "INBOX" || !first.Date.Before(last.Date) || first.Date.Unix() == 1001 {
		t.Errorf("first %s %v, last %v", first.Mailbox, first.Date, last.Date)
	}

	// Large messages end it sooner.
	for i := range 3 {
		meta := &bongov1.MailMeta{Guid: fmt.Sprintf("big%d", i), MessageId: fmt.Sprintf("<b%d@x>", i), ReceivedAt: int64(5000 + i),
			RawMessage: &bongov1.BlobRef{Hash: strings.Repeat("0", 64), Size: maxThreadBytes/2 - 1}}
		if i > 0 {
			meta.InReplyTo = "<b0@x>"
		}
		if _, err := boxes.DeliverMessage("u1", "INBOX", meta, 0); err != nil {
			t.Fatal(err)
		}
	}
	if d, more := h.loadThreadMessageDetails("u1", "big0", "INBOX"); len(d) != 2 || more != 0 {
		t.Errorf("%d shown, %d more; want 2 and 0", len(d), more)
	}
	meta := &bongov1.MailMeta{Guid: "big3", MessageId: "<b3@x>", InReplyTo: "<b0@x>", ReceivedAt: 6000, RawMessage: &bongov1.BlobRef{Hash: strings.Repeat("0", 64), Size: 10}}
	if _, err := boxes.DeliverMessage("u1", "INBOX", meta, 0); err != nil {
		t.Fatal(err)
	}
	if d, more := h.loadThreadMessageDetails("u1", "big0", "INBOX"); len(d) != 2 || more != 1 {
		t.Errorf("%d shown, %d more; want 2 and 1", len(d), more)
	}
}

func TestCreateFolderLimit(t *testing.T) {
	_, boxes := newMailLimitsHandler(t)
	boxes.SetLimits(2, 100)
	h := &FolderShareHandler{mailboxes: boxes}
	req := withUserContext(httptest.NewRequest("POST", "/settings/folders/create", strings.NewReader("name=More")), "u1", "u1@x")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.CreateFolder(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String()+fmt.Sprint(w.Header()), i18n.T("en", "folders.errTooMany")) {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
}
