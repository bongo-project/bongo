package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// countingLocator counts guid lookups made through the search handler.
type countingLocator struct {
	guidLocator
	calls atomic.Int32
}

func (c *countingLocator) ListGUIDMessages(userID string, guidSet map[string]bool, exclude func(string) bool, keep func(*bongov1.MailboxMessage) bool, offset, limit int) ([]*bongov1.MailboxMessage, []string, int, error) {
	c.calls.Add(1)
	return c.guidLocator.ListGUIDMessages(userID, guidSet, exclude, keep, offset, limit)
}

type searchFixture struct {
	*viewFixture
	sm      *store.SearchManager
	locator *countingLocator
	srouter http.Handler
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	f := newViewFixture(t)
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sm.Close() })
	sh := NewSearchHandler(f.ps, f.mailboxes, sm)
	loc := &countingLocator{guidLocator: f.mailboxes}
	sh.locator = loc
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			user := req.Header.Get("X-Test-User")
			if user == "" {
				user = "user1"
			}
			next.ServeHTTP(w, req.WithContext(middleware.WithUserContext(req.Context(), user, user+"@example.com")))
		})
	})
	r.Get("/search", sh.Search)
	return &searchFixture{viewFixture: f, sm: sm, locator: loc, srouter: r}
}

// seed delivers a message and indexes it under the word "zebra".
func (f *searchFixture) seed(user, mailbox, guid string, at int64) uint32 {
	f.t.Helper()
	uid := f.deliver(seedMsg{user: user, mailbox: mailbox, guid: guid, at: at})
	if err := f.sm.IndexMail(user, guid, "zebra "+guid, "x@y.test", nil, "", at, false, nil); err != nil {
		f.t.Fatal(err)
	}
	return uid
}

func (f *searchFixture) search(q, user string) string {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/search?"+q, nil)
	req.Header.Set("X-Test-User", user)
	w := httptest.NewRecorder()
	f.srouter.ServeHTTP(w, req)
	return w.Body.String()
}

func TestSearchResultsShowRealFolder(t *testing.T) {
	f := newSearchFixture(t)
	uidD := f.seed("user1", "DMARC", "g-dmarc", 100)
	uidJ := f.seed("user1", "Junk", "g-junk", 200)
	uidT := f.seed("user1", "Trash", "g-trash", 300)
	f.seed("user1", "Projects", "g-proj", 400)

	body := f.search("q=zebra", "user1")
	for _, want := range []string{
		fmt.Sprintf(`href="/mail/DMARC/%d"`, uidD),
		fmt.Sprintf(`href="/mail/Junk/%d"`, uidJ),
		fmt.Sprintf(`href="/mail/Trash/%d"`, uidT),
		`>DMARC<`, `>Junk<`, `>Trash<`, `>Projects<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, "/INBOX/0") {
		t.Errorf("body links to the INBOX/0 fallback")
	}
}

func TestSearchResultsDropExpunged(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "keep", 100)
	uid := f.seed("user1", "INBOX", "gone", 200)
	f.expunge("user1", "INBOX", uid)

	body := f.search("q=zebra", "user1")
	if strings.Contains(body, "subj-gone") {
		t.Errorf("expunged message listed")
	}
	if !strings.Contains(body, "subj-keep") {
		t.Errorf("kept message missing")
	}
	if strings.Contains(body, "/INBOX/0") {
		t.Errorf("fallback link present")
	}
}

func TestSearchLocatesOncePerRequest(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "a", 100)
	f.seed("user1", "DMARC", "b", 200)
	f.seed("user1", "Projects", "c", 300)
	f.search("q=zebra", "user1")
	if got := f.locator.calls.Load(); got != 1 {
		t.Errorf("locator calls = %d, want 1", got)
	}
}

func TestSearchResultsOwnKeyspaceOnly(t *testing.T) {
	f := newSearchFixture(t)
	f.seed("user1", "DMARC", "mine", 100)
	f.seed("user2", "DMARC", "theirs", 200)
	body := f.search("q=zebra", "user1")
	if strings.Contains(body, "subj-theirs") || !strings.Contains(body, "subj-mine") {
		t.Errorf("body should list only user1's message")
	}
}

func TestSearchCountsOnlyMail(t *testing.T) {
	f := newSearchFixture(t)
	for i := range searchResultsPerPage + 1 {
		f.seed("user1", "INBOX", fmt.Sprintf("m%02d", i), int64(100+i))
	}
	for i := range 30 {
		if err := f.sm.IndexContact("user1", fmt.Sprintf("c%d", i), "zebra person", "z@y.test", "", ""); err != nil {
			t.Fatal(err)
		}
		if err := f.sm.IndexEvent("user1", fmt.Sprintf("e%d", i), "zebra event", "", "", 1, 2); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(q string) int { return strings.Count(f.search(q, "user1"), `class="search-result `) }
	if got := rows("q=zebra"); got != searchResultsPerPage {
		t.Errorf("page 1 rows = %d, want %d", got, searchResultsPerPage)
	}
	if got := rows("q=zebra&page=2"); got != 1 {
		t.Errorf("page 2 rows = %d, want 1", got)
	}
	if got := rows("q=zebra&page=3"); got != 0 {
		t.Errorf("page 3 rows = %d, want 0", got)
	}
}
