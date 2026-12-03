package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
)

// mailboxUIDs is the uids in a folder, which is what the keyspace holds.
func (f *viewFixture) mailboxUIDs(user, mailbox string) map[uint32]string {
	f.t.Helper()
	msgs, err := f.mailboxes.ListMessages(user, mailbox)
	if err != nil {
		return map[uint32]string{}
	}
	out := make(map[uint32]string, len(msgs))
	for _, m := range msgs {
		out[m.Uid] = m.MailGuid
	}
	return out
}

func (f *searchFixture) postSearch(path, user string, form url.Values) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Test-User", user)
	w := httptest.NewRecorder()
	f.srouter.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestBulkSearchRefusesBareUIDsAndMissingQuery(t *testing.T) {
	f := newViewFixture(t)
	f.deliver(seedMsg{mailbox: "INBOX", guid: "a"})

	tests := []struct {
		name string
		path string
		form url.Values
	}{
		{"bare uids", "/search/bulk?q=report", url.Values{"action": {"flag"}, "uids": {"1"}}},
		{"no q and no participant", "/search/bulk", url.Values{"action": {"flag"}, "targets": {"1:INBOX"}}},
		{"empty q", "/search/bulk?q=", url.Values{"action": {"flag"}, "targets": {"1:INBOX"}}},
		{"q only in the body", "/search/bulk", url.Values{"q": {"report"}, "action": {"flag"}, "targets": {"1:INBOX"}}},
		{"invalid participant", "/search/bulk?participant=not-an-address", url.Values{"action": {"flag"}, "targets": {"1:INBOX"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _ := f.post(tt.path, "user1", tt.form)
			if code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", code)
			}
		})
	}
	msgs, _ := f.mailboxes.ListMessages("user1", "INBOX")
	if len(msgs) != 1 || msgs[0].Flags&store.FlagFlagged != 0 {
		t.Errorf("a refused request changed the message: %+v", msgs)
	}
}

func TestBulkSearchMoveTouchesOnlyTheNamedFolder(t *testing.T) {
	f := newViewFixture(t)
	inbox := f.deliver(seedMsg{mailbox: "INBOX", guid: "in"})
	work := f.deliver(seedMsg{mailbox: "Work", guid: "wk"})
	if err := f.mailboxes.CreateMailbox("user1", "DMARC"); err != nil {
		t.Fatal(err)
	}
	if inbox != work {
		t.Fatalf("fixture needs a shared uid, got %d and %d", inbox, work)
	}

	code, body := f.post("/search/bulk?q=report", "user1", url.Values{
		"action": {"move"}, "destination": {"DMARC"}, "targets": {"1:INBOX"},
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	if got := f.mailboxUIDs("user1", "DMARC"); len(got) != 1 {
		t.Fatalf("DMARC holds %v, want the moved message", got)
	} else {
		for _, guid := range got {
			if guid != "in" {
				t.Errorf("DMARC holds %q, want the INBOX message", guid)
			}
		}
	}
	if got := f.mailboxUIDs("user1", "INBOX"); len(got) != 0 {
		t.Errorf("INBOX still holds %v", got)
	}
	if got := f.mailboxUIDs("user1", "Work"); got[work] != "wk" || len(got) != 1 {
		t.Errorf("Work uid %d was touched: %v", work, got)
	}
}

func TestBulkSearchStaysInTheSessionUsersKeyspace(t *testing.T) {
	f := newViewFixture(t)
	f.deliver(seedMsg{user: "user1", mailbox: "INBOX", guid: "mine"})
	f.deliver(seedMsg{user: "user2", mailbox: "Secret", guid: "theirs"})
	f.deliver(seedMsg{user: "user2", mailbox: "INBOX", guid: "theirs-inbox"})

	tests := []struct {
		name string
		form url.Values
	}{
		{"target in a folder only user2 has", url.Values{"action": {"delete"}, "targets": {"1:Secret"}}},
		{"flag a folder only user2 has", url.Values{"action": {"flag"}, "targets": {"1:Secret"}}},
		{"destination only user2 has", url.Values{"action": {"move"}, "destination": {"Secret"}, "targets": {"1:INBOX"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _ := f.post("/search/bulk?q=report", "user1", tt.form)
			if code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", code)
			}
		})
	}
	if got := f.mailboxUIDs("user1", "INBOX"); len(got) != 1 || got[1] != "mine" {
		t.Errorf("user1 INBOX changed: %v", got)
	}
	if got := f.mailboxUIDs("user2", "Secret"); len(got) != 1 || got[1] != "theirs" {
		t.Errorf("user2 Secret changed: %v", got)
	}
	if got := f.mailboxUIDs("user2", "INBOX"); len(got) != 1 || got[1] != "theirs-inbox" {
		t.Errorf("user2 INBOX changed: %v", got)
	}
	if msgs, _ := f.mailboxes.ListMessages("user2", "Secret"); msgs[0].Flags&store.FlagFlagged != 0 {
		t.Error("user2's message was flagged")
	}
}

func TestBulkSearchMoveSkipsSameFolderAndRefusesUnknownDestination(t *testing.T) {
	f := newViewFixture(t)
	f.deliver(seedMsg{mailbox: "DMARC", guid: "d1"})
	f.deliver(seedMsg{mailbox: "INBOX", guid: "i1"})

	// One selected row is already in the destination: it stays as it is, with
	// the same uid, and the other still moves.
	code, body := f.post("/search/bulk?q=report", "user1", url.Values{
		"action": {"move"}, "destination": {"DMARC"}, "targets": {"1:DMARC", "1:INBOX"},
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	got := f.mailboxUIDs("user1", "DMARC")
	if got[1] != "d1" || len(got) != 2 {
		t.Errorf("DMARC holds %v, want d1 at uid 1 and the moved message", got)
	}
	if left := f.mailboxUIDs("user1", "INBOX"); len(left) != 0 {
		t.Errorf("INBOX still holds %v", left)
	}

	// Only same-folder rows: nothing changes.
	before := f.mailboxUIDs("user1", "DMARC")
	if code, _ := f.post("/search/bulk?q=report", "user1", url.Values{
		"action": {"move"}, "destination": {"DMARC"}, "targets": {"1:DMARC"},
	}); code != http.StatusOK {
		t.Errorf("same-folder move status = %d, want 200", code)
	}
	after := f.mailboxUIDs("user1", "DMARC")
	if len(after) != len(before) || after[1] != "d1" {
		t.Errorf("same-folder move changed DMARC: %v -> %v", before, after)
	}

	// A destination that is not a folder fails up front, before any move.
	f.deliver(seedMsg{mailbox: "INBOX", guid: "i2"})
	if code, _ := f.post("/search/bulk?q=report", "user1", url.Values{
		"action": {"move"}, "destination": {"Nowhere"}, "targets": {"2:INBOX"},
	}); code != http.StatusBadRequest {
		t.Errorf("unknown destination status = %d, want 400", code)
	}
	if got := f.mailboxUIDs("user1", "INBOX"); len(got) != 1 {
		t.Errorf("INBOX = %v, want i2 untouched", got)
	}
}

func TestBulkSearchDeleteTakesOnlyTheSelectedMessageNotItsThread(t *testing.T) {
	newThreadFixture := func(t *testing.T) (*viewFixture, uint32, uint32) {
		f := newViewFixture(t)
		f.handler.SetThreadStore(store.NewThreadStore(f.ps, f.mailboxes))
		root := f.deliver(seedMsg{mailbox: "INBOX", guid: "root", from: "ann@x.test", messageID: "<root@x.test>", at: 100})
		reply := f.deliver(seedMsg{mailbox: "INBOX", guid: "reply", from: "ann@x.test", messageID: "<reply@x.test>", inReplyTo: "<root@x.test>", at: 200})
		return f, root, reply
	}

	t.Run("search", func(t *testing.T) {
		f, root, reply := newThreadFixture(t)
		code, body := f.post("/search/bulk?q=report", "user1", url.Values{"action": {"delete"}, "targets": {"1:INBOX"}})
		if code != http.StatusOK {
			t.Fatalf("status = %d, body %q", code, body)
		}
		if got := f.mailboxUIDs("user1", "Trash"); len(got) != 1 {
			t.Errorf("Trash holds %v, want only the selected message", got)
		}
		if got := f.mailboxUIDs("user1", "INBOX"); len(got) != 1 || got[reply] != "reply" {
			t.Errorf("INBOX holds %v, want the reply left alone (root uid %d)", got, root)
		}
	})

	// The same thread through a thread-grouped view still goes as a whole, so
	// the test above cannot pass because the thread store found nothing.
	t.Run("participant view still expands", func(t *testing.T) {
		f, _, _ := newThreadFixture(t)
		code, body := f.post("/search/bulk?participant=ann%40x.test", "user1", url.Values{"action": {"delete"}, "targets": {"1:INBOX"}})
		if code != http.StatusOK {
			t.Fatalf("status = %d, body %q", code, body)
		}
		if got := f.mailboxUIDs("user1", "Trash"); len(got) != 2 {
			t.Errorf("Trash holds %v, want the whole thread", got)
		}
	})
}

func TestBulkSearchLogDoesNotCarryTheQuery(t *testing.T) {
	f := newViewFixture(t)
	f.deliver(seedMsg{mailbox: "INBOX", guid: "a"})
	code, _ := f.post("/search/bulk?"+url.Values{"q": {"hunter2-secret-query"}}.Encode(), "user1", url.Values{"action": {"mark-read"}, "targets": {"1:INBOX"}})
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	logged := f.logs.String()
	if !strings.Contains(logged, "web: bulk action") {
		t.Fatalf("no bulk log line: %q", logged)
	}
	if strings.Contains(logged, "hunter2") || strings.Contains(logged, "secret-query") {
		t.Errorf("the log carries the query: %q", logged)
	}
}

func TestSearchPartialCarriesBulkMarkup(t *testing.T) {
	f := newSearchFixture(t)
	for i := range 26 {
		f.seed("user1", "DMARC", "g"+string(rune('a'+i)), int64(100+i))
	}
	f.mailboxes.CreateMailbox("user1", "Work")

	req := httptest.NewRequest(http.MethodGet, "/search?q=zebra&page=2", nil)
	req.Header.Set("X-Test-User", "user1")
	req.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	f.srouter.ServeHTTP(w, req)
	body := w.Body.String()

	if strings.Contains(body, "<html") || strings.Contains(body, "<aside") {
		t.Errorf("an HX request got the full layout")
	}
	if !regexp.MustCompile(`data-sel-key="\d+:DMARC"`).MatchString(body) {
		t.Errorf("no data-sel-key row: %s", body)
	}
	for _, want := range []string{
		`data-real-mailbox="DMARC"`,
		`data-bulk-url="/search/bulk?q=zebra"`,
		`data-list-url="/search?q=zebra&amp;page=2"`,
		`class="bulk-toolbar"`, `x-model="bulkMoveTo"`, `<option value="Work">Work</option>`,
		`class="msg-list`, `class="msg-check"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("partial missing %q", want)
		}
	}
	if strings.Contains(body, `<option value="unread">`) || strings.Contains(body, `<option value="all-mail">`) {
		t.Error("the Move list offers a virtual mailbox")
	}

	full := f.search("q=zebra", "user1")
	if !strings.Contains(full, "<aside") {
		t.Error("a plain GET lost the layout")
	}
}

// A deleted hit leaves the page, except that a message moved to Trash is still
// listed under Trash (it is still the user's mail); one deleted from Trash is
// expunged and gone.
func TestSearchAfterBulkDelete(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "keep", 100)
	f.seed("user1", "INBOX", "bin", 200)

	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"delete"}, "targets": {"2:INBOX"}})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	page := f.search("q=zebra", "user1")
	if !strings.Contains(page, `data-sel-key="1:Trash"`) || !strings.Contains(page, "subj-bin") || !strings.Contains(page, "subj-keep") {
		t.Errorf("a message moved to Trash should be listed under Trash: %s", page)
	}

	code, body = f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"delete"}, "targets": {"1:Trash"}})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	page = f.search("q=zebra", "user1")
	if strings.Contains(page, "subj-bin") || !strings.Contains(page, "subj-keep") {
		t.Errorf("a message deleted from Trash should be gone: %s", page)
	}
}

// Every bulk route refuses a request naming more than maxBulkTargets messages
// before any write, and accepts one at the cap.
func TestBulkActionCapsTargets(t *testing.T) {
	repeat := func(v string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = v
		}
		return out
	}
	tests := []struct {
		name string
		path string
		form url.Values
		want int
	}{
		{"search over the cap", "/search/bulk?q=report", url.Values{"action": {"flag"}, "targets": repeat("1:INBOX", maxBulkTargets+1)}, http.StatusBadRequest},
		{"search at the cap", "/search/bulk?q=report", url.Values{"action": {"flag"}, "targets": repeat("1:INBOX", maxBulkTargets)}, http.StatusOK},
		{"folder over the cap", "/mail/INBOX/bulk", url.Values{"action": {"flag"}, "uids": repeat("1", maxBulkTargets+1)}, http.StatusBadRequest},
		{"folder at the cap", "/mail/INBOX/bulk", url.Values{"action": {"flag"}, "uids": repeat("1", maxBulkTargets)}, http.StatusOK},
		{"uids and targets counted together", "/search/bulk?q=report", url.Values{"action": {"flag"}, "uids": repeat("1", 100), "targets": repeat("1:INBOX", maxBulkTargets-99)}, http.StatusBadRequest},
		{"body over the byte bound", "/search/bulk?q=report", url.Values{"action": {"flag"}, "targets": {"1:INBOX"}, "pad": {strings.Repeat("x", bulkFormMaxBytes)}}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newViewFixture(t)
			f.deliver(seedMsg{mailbox: "INBOX", guid: "a"})
			code, body := f.post(tt.path, "user1", tt.form)
			if code != tt.want {
				t.Fatalf("status = %d, want %d, body %q", code, tt.want, body)
			}
			msgs, err := f.mailboxes.ListMessages("user1", "INBOX")
			if err != nil || len(msgs) != 1 {
				t.Fatalf("INBOX = %v, %v", msgs, err)
			}
			flagged := msgs[0].Flags&store.FlagFlagged != 0
			if flagged != (tt.want == http.StatusOK) {
				t.Errorf("flagged = %v after status %d", flagged, code)
			}
		})
	}
}

// A hit moved from search stays in the results, listed under its new folder.
func TestSearchAfterBulkMove(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "stay", 100)
	f.seed("user1", "INBOX", "go", 200)
	if err := f.mailboxes.CreateMailbox("user1", "Work"); err != nil {
		t.Fatal(err)
	}

	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{
		"action": {"move"}, "destination": {"Work"}, "targets": {"2:INBOX"},
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	page := f.search("q=zebra", "user1")
	for _, want := range []string{`data-sel-key="1:Work"`, `href="/mail/Work/1"`, "subj-go", `data-sel-key="1:INBOX"`, "subj-stay"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, `data-sel-key="2:INBOX"`) {
		t.Error("the moved hit is still listed under INBOX")
	}
}
