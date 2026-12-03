package handlers

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// flaggedCount is how many messages of a folder carry the flagged flag.
func (f *searchFixture) flaggedCount(user, mailbox string) int {
	f.t.Helper()
	msgs, err := f.mailboxes.ListMessages(user, mailbox)
	if err != nil {
		return 0
	}
	n := 0
	for _, m := range msgs {
		if m.Flags&store.FlagFlagged != 0 {
			n++
		}
	}
	return n
}

func (f *searchFixture) countIn(user, mailbox string) int {
	return len(f.mailboxUIDs(user, mailbox))
}

// seedOther delivers a message that the word "zebra" does not find.
func (f *searchFixture) seedOther(user, mailbox, guid string, at int64) {
	f.t.Helper()
	f.deliver(seedMsg{user: user, mailbox: mailbox, guid: guid, at: at})
	if err := f.sm.IndexMail(user, guid, "giraffe "+guid, "x@y.test", nil, "", at, false, nil); err != nil {
		f.t.Fatal(err)
	}
}

func TestBulkSearchAllMovesEveryHit(t *testing.T) {
	f := newSearchFixture(t)
	if err := f.mailboxes.CreateMailbox("user1", "DMARC"); err != nil {
		t.Fatal(err)
	}
	for i := range 120 {
		box := "INBOX"
		if i%2 == 1 {
			box = "Work"
		}
		f.seed("user1", box, fmt.Sprintf("z%03d", i), int64(1000+i))
	}
	for i := range 10 {
		box := "INBOX"
		if i%2 == 1 {
			box = "Work"
		}
		f.seedOther("user1", box, fmt.Sprintf("o%02d", i), int64(100+i))
	}
	for i := range 5 {
		f.seed("user2", "INBOX", fmt.Sprintf("u%d", i), int64(100+i))
	}

	code, body := f.postSearch("/search/bulk?q=zebra&page=3", "user1", url.Values{"action": {"move"}, "destination": {"DMARC"}, "all": {"1"}})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	if !strings.Contains(body, "120 messages updated") {
		t.Errorf("body = %q, want the changed count", body)
	}
	guids := f.mailboxUIDs("user1", "DMARC")
	if len(guids) != 120 {
		t.Fatalf("DMARC holds %d, want 120", len(guids))
	}
	for _, g := range guids {
		if !strings.HasPrefix(g, "z") {
			t.Errorf("DMARC holds the non-matching message %q", g)
		}
	}
	if got := f.countIn("user1", "INBOX") + f.countIn("user1", "Work"); got != 10 {
		t.Errorf("non-matching messages left = %d, want 10", got)
	}
	if got := f.countIn("user2", "INBOX"); got != 5 {
		t.Errorf("user2 INBOX = %d, want 5 untouched", got)
	}
	if got := f.countIn("user2", "DMARC"); got != 0 {
		t.Errorf("user2 DMARC = %d, want 0", got)
	}
}

func TestBulkSearchAllStopsAtTheDisplayedCap(t *testing.T) {
	f := newSearchFixture(t)
	for i := range searchResultLimit + 5 {
		f.seed("user1", "INBOX", fmt.Sprintf("m%03d", i), int64(1000+i))
	}
	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"flag"}, "all": {"1"}})
	if code != http.StatusOK {
		t.Fatalf("status = %d, body %q", code, body)
	}
	if got := f.flaggedCount("user1", "INBOX"); got != searchResultLimit {
		t.Errorf("flagged = %d, want %d", got, searchResultLimit)
	}
	if !strings.Contains(body, fmt.Sprintf("%d messages updated", searchResultLimit)) {
		t.Errorf("body = %q", body)
	}

	page := f.search("q=zebra", "user1")
	for _, want := range []string{`data-total="200"`, "data-capped", "First %d results: select them all", "First %d results selected"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
}

// The cap is the index's: a search that returned the limit's worth of hits is
// marked capped even when some hits sit in no folder and are dropped, so the
// list is shorter than the limit.
func TestSearchPageCappedCountsHitsBeforeLocation(t *testing.T) {
	f := newSearchFixture(t)
	for i := range searchResultLimit - 10 {
		f.seed("user1", "INBOX", fmt.Sprintf("m%03d", i), int64(1000+i))
	}
	// Indexed but in no folder, as after an expunge the index has not caught up with.
	for i := range 10 {
		if err := f.sm.IndexMail("user1", fmt.Sprintf("gone%02d", i), "zebra gone", "x@y.test", nil, "", int64(500+i), false, nil); err != nil {
			t.Fatal(err)
		}
	}
	page := f.search("q=zebra", "user1")
	for _, want := range []string{fmt.Sprintf(`data-total="%d"`, searchResultLimit-10), "data-capped", "First %d results: select them all"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
}

// A message that stopped matching since the page was drawn is left alone, and
// one that is still a hit is acted on.
func TestBulkSearchAllRerunsTheSearch(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "a", 100)
	f.seed("user1", "INBOX", "b", 200)
	if err := f.sm.IndexMail("user1", "a", "giraffe a", "x@y.test", nil, "", 100, false, nil); err != nil {
		t.Fatal(err)
	}
	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"flag"}, "all": {"1"}})
	if code != http.StatusOK || !strings.Contains(body, "1 messages updated") {
		t.Fatalf("status = %d, body %q", code, body)
	}
	msgs, _ := f.mailboxes.ListMessages("user1", "INBOX")
	for _, m := range msgs {
		flagged := m.Flags&store.FlagFlagged != 0
		if flagged != (m.MailGuid == "b") {
			t.Errorf("%s flagged = %v", m.MailGuid, flagged)
		}
	}
}

func TestBulkSearchAllRefusals(t *testing.T) {
	tests := []struct {
		name string
		path string
		form url.Values
	}{
		{"with targets", "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {"1"}, "targets": {"1:INBOX"}}},
		{"all=true", "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {"true"}}},
		{"all=0", "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {"0"}}},
		{"all=0 with targets", "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {"0"}, "targets": {"1:INBOX"}}},
		{"empty all", "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {""}, "targets": {"1:INBOX"}}},
		{"with uids", "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {"1"}, "uids": {"1"}}},
		{"q only in the body", "/search/bulk", url.Values{"q": {"zebra"}, "action": {"flag"}, "all": {"1"}}},
		{"empty q", "/search/bulk?q=", url.Values{"action": {"flag"}, "all": {"1"}}},
		{"participant", "/search/bulk?participant=a%40b.test", url.Values{"action": {"flag"}, "all": {"1"}}},
		{"participant and all in the URL", "/search/bulk?participant=a%40b.test&all=1", url.Values{"action": {"flag"}}},
		{"unknown destination", "/search/bulk?q=zebra", url.Values{"action": {"move"}, "destination": {"Nowhere"}, "all": {"1"}}},
		{"destination of another user", "/search/bulk?q=zebra", url.Values{"action": {"move"}, "destination": {"Secret"}, "all": {"1"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSearchFixture(t)
			f.seed("user1", "INBOX", "a", 100)
			f.seed("user2", "Secret", "theirs", 100)
			code, body := f.postSearch(tt.path, "user1", tt.form)
			if code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400, body %q", code, body)
			}
			if got := f.flaggedCount("user1", "INBOX"); got != 0 {
				t.Errorf("a refused request flagged %d", got)
			}
			if got := f.countIn("user1", "INBOX"); got != 1 {
				t.Errorf("INBOX = %d, want the message left", got)
			}
			if got := f.countIn("user2", "Secret"); got != 1 {
				t.Errorf("user2 Secret = %d", got)
			}
		})
	}

	t.Run("unknown destination with no hits", func(t *testing.T) {
		f := newSearchFixture(t)
		code, _ := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"move"}, "destination": {"Nowhere"}, "all": {"1"}})
		if code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", code)
		}
	})

	t.Run("no search handler", func(t *testing.T) {
		f := newSearchFixture(t)
		f.seed("user1", "INBOX", "a", 100)
		f.handler.SetSearchHandler(nil)
		code, _ := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"flag"}, "all": {"1"}})
		if code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", code)
		}
		if got := f.flaggedCount("user1", "INBOX"); got != 0 {
			t.Errorf("flagged %d without a search handler", got)
		}
	})

	t.Run("nothing searchable", func(t *testing.T) {
		f := newSearchFixture(t)
		f.seed("user1", "INBOX", "a", 100)
		code, body := f.postSearch("/search/bulk?q=%3A%3A%3A", "user1", url.Values{"action": {"flag"}, "all": {"1"}})
		if code != http.StatusOK || !strings.Contains(body, "0 messages updated") {
			t.Errorf("status = %d, body %q, want 200 with nothing updated", code, body)
		}
		if got := f.flaggedCount("user1", "INBOX"); got != 0 {
			t.Errorf("flagged %d for an unsearchable query", got)
		}
	})
}

func TestBulkSearchAllCountsOnlyWrites(t *testing.T) {
	f := newSearchFixture(t)
	for i := range 4 {
		box := "INBOX"
		if i%2 == 1 {
			box = "Work"
		}
		f.seed("user1", box, fmt.Sprintf("m%d", i), int64(100+i))
	}
	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"move"}, "destination": {"INBOX"}, "all": {"1"}})
	if code != http.StatusOK || !strings.Contains(body, "2 messages updated") {
		t.Errorf("status = %d, body %q, want 2 of 4 updated", code, body)
	}
	if got := f.countIn("user1", "INBOX"); got != 4 {
		t.Errorf("INBOX = %d, want 4", got)
	}
}

func TestBulkSearchTargetsReplyWithCount(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "a", 100)
	f.seed("user1", "INBOX", "b", 200)
	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"flag"}, "targets": {"1:INBOX", "2:INBOX"}})
	if code != http.StatusOK || !strings.Contains(body, "2 messages updated") {
		t.Errorf("status = %d, body %q", code, body)
	}
}

func TestBulkSearchAllLogDoesNotCarryTheQuery(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "a", 100)
	code, _ := f.postSearch("/search/bulk?"+url.Values{"q": {"zebra hunter2-secret-query"}}.Encode(), "user1", url.Values{"action": {"mark-read"}, "all": {"1"}})
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	logged := f.logs.String()
	if !strings.Contains(logged, "web: bulk action") || !strings.Contains(logged, "all=true") {
		t.Fatalf("no bulk log line: %q", logged)
	}
	if strings.Contains(logged, "hunter2") || strings.Contains(logged, "zebra") {
		t.Errorf("the log carries the query: %q", logged)
	}
}

func TestSearchPageOffersSelectAllOnlyBeyondOnePage(t *testing.T) {
	f := newSearchFixture(t)
	for i := range 26 {
		f.seed("user1", "INBOX", fmt.Sprintf("m%02d", i), int64(100+i))
	}
	body := f.search("q=zebra", "user1")
	for _, want := range []string{`data-total="26"`, `data-select-all-format="Select all %d results"`, `data-all-selected-format="All %d results selected"`, `x-on:click="selectAllResults()"`, `data-confirm-delete-all-format="Delete %d messages? Messages that are already in Trash are deleted permanently."`} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(body, "data-capped") {
		t.Error("an uncapped search is marked capped")
	}

	small := newSearchFixture(t)
	for i := range 10 {
		small.seed("user1", "INBOX", fmt.Sprintf("m%02d", i), int64(100+i))
	}
	body = small.search("q=zebra", "user1")
	for _, bad := range []string{"data-total", "selectAllResults", "data-select-all-format", "data-confirm-delete-all-format"} {
		if strings.Contains(body, bad) {
			t.Errorf("a one-page result carries %q", bad)
		}
	}
}

// failAfterApplier lets n commands through and then fails every one.
type failAfterApplier struct {
	inner store.RaftApplier
	left  int
}

func (a *failAfterApplier) ApplyCommand(cmd *bongov1.RaftCommand, timeout time.Duration) error {
	if a.left <= 0 {
		return fmt.Errorf("injected failure")
	}
	a.left--
	return a.inner.ApplyCommand(cmd, timeout)
}

func TestBulkSearchAllReportsAPartialFailure(t *testing.T) {
	f := newSearchFixture(t)
	if err := f.mailboxes.CreateMailbox("user1", "DMARC"); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		f.seed("user1", "INBOX", fmt.Sprintf("m%d", i), int64(100+i))
	}
	fa := &failAfterApplier{inner: f.applier, left: 2}
	f.handler.mailboxes = store.NewMailboxStore(f.ps, fa)

	code, body := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"move"}, "destination": {"DMARC"}, "all": {"1"}})
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d, body %q", code, body)
	}
	m := regexp.MustCompile(`^(\d+) messages updated; (\d+) were not changed`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("body %q does not report both counts", body)
	}
	moved := f.countIn("user1", "DMARC")
	if moved == 0 || moved >= 6 {
		t.Fatalf("DMARC holds %d, want a partial move", moved)
	}
	if m[1] != fmt.Sprint(moved) || m[2] != fmt.Sprint(6-moved) {
		t.Errorf("body %q, want %d changed and %d not", body, moved, 6-moved)
	}
	if left := f.countIn("user1", "INBOX"); left != 6-moved {
		t.Errorf("INBOX holds %d, want %d", left, 6-moved)
	}
}
