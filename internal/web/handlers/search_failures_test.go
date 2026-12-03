package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// failingLocator fails every folder lookup. Its error names a folder, which
// must never reach the log.
type failingLocator struct{}

func (failingLocator) ListGUIDMessages(string, map[string]bool, func(string) bool, func(*bongov1.MailboxMessage) bool, int, int) ([]*bongov1.MailboxMessage, []string, int, error) {
	return nil, nil, 0, errors.New("pebble: reading Secret Folder")
}

// userKeys reads every key and value of a user, to show a request wrote
// nothing.
func (f *viewFixture) userKeys(user string) map[string]string {
	f.t.Helper()
	it, err := f.ps.PrefixScan([]byte("/user/" + user + "/"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer it.Close()
	out := map[string]string{}
	for it.Next() {
		v, err := it.Value()
		if err != nil {
			f.t.Fatal(err)
		}
		out[string(it.Key())] = string(v)
	}
	return out
}

// Not parallel: it swaps the default logger.
func TestSearchLocateFailureShowsError(t *testing.T) {
	lb := &logBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lb, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	f := newSearchFixture(t)
	f.seed("user1", "INBOX", "hit", 100)
	f.locator.guidLocator = failingLocator{}

	body := f.search("q=zebra", "user1")
	if !strings.Contains(body, "Search could not be run") {
		t.Errorf("error state missing: %s", body)
	}
	for _, not := range []string{"No messages match", "results-query", "subj-hit"} {
		if strings.Contains(body, not) {
			t.Errorf("a failed lookup shows %q", not)
		}
	}
	logs := lb.sb.String()
	for _, want := range []string{"level=WARN", "web: search failed", "user_id=user1", "error_class=locate"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log missing %q: %s", want, logs)
		}
	}
	for _, leak := range []string{"Secret", "zebra", "error="} {
		if strings.Contains(logs, leak) {
			t.Errorf("log carries %q: %s", leak, logs)
		}
	}

	// Select-all re-runs the same search and so refuses, writing nothing.
	before := f.userKeys("user1")
	status, _ := f.postSearch("/search/bulk?q=zebra", "user1", url.Values{"action": {"flag"}, "all": {"1"}})
	if status == http.StatusOK {
		t.Errorf("select-all after a failed lookup answered %d", status)
	}
	if !maps.Equal(before, f.userKeys("user1")) {
		t.Error("select-all after a failed lookup wrote")
	}
}

// A bulk request whose folder listing fails answers 500 and writes nothing,
// on every route that needs the user's folders.
func TestBulkFolderListingFailure(t *testing.T) {
	f := newSearchFixture(t)
	uid := f.seed("user1", "INBOX", "hit", 100)
	f.deliver(seedMsg{user: "user1", mailbox: "Archive", guid: "other", at: 50})
	f.handler.listFolders = func(string) ([]*bongov1.MailboxMeta, error) {
		return nil, errors.New("pebble: closed")
	}
	target := fmt.Sprintf("%d:INBOX", uid)

	tests := []struct {
		name   string
		search bool
		path   string
		form   url.Values
	}{
		{"search select-all", true, "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "all": {"1"}}},
		{"search targets", true, "/search/bulk?q=zebra", url.Values{"action": {"flag"}, "targets": {target}}},
		{"to-me targets", false, "/mail/view/to-me/bulk", url.Values{"action": {"flag"}, "targets": {target}}},
		{"folder move", false, "/mail/INBOX/bulk", url.Values{"action": {"move"}, "destination": {"Archive"}, "uids": {fmt.Sprint(uid)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := f.userKeys("user1")
			var status int
			var body string
			if tc.search {
				status, body = f.postSearch(tc.path, "user1", tc.form)
			} else {
				status, body = f.post(tc.path, "user1", tc.form)
			}
			if status != http.StatusInternalServerError {
				t.Errorf("status = %d (%q), want 500", status, body)
			}
			if strings.Contains(body, "updated") {
				t.Errorf("failed request reports an update: %q", body)
			}
			if !maps.Equal(before, f.userKeys("user1")) {
				t.Error("failed request wrote")
			}
		})
	}
}

// A result with no subject shows the placeholder of the user's locale.
func TestSearchNoSubjectIsLocalised(t *testing.T) {
	f := newSearchFixture(t)
	meta := &bongov1.MailMeta{Guid: "blank", From: "x@y.test", ReceivedAt: 100}
	if _, err := f.mailboxes.DeliverMessage("user1", "INBOX", meta, 0); err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.applier.ApplyCommand(&bongov1.RaftCommand{
		Op: bongov1.Op_OP_PUT, Key: []byte("/user/user1/mail/blank"), Value: b,
	}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := f.sm.IndexMail("user1", "blank", "", "x@y.test", nil, "zebra", 100, false, nil); err != nil {
		t.Fatal(err)
	}

	tests := []struct{ locale, want string }{
		{"en", "(no subject)"},
		{"de", "(kein Betreff)"},
		{"es", "(sin asunto)"},
		{"fr", "(sans objet)"},
		{"pt_BR", "(sem assunto)"},
	}
	for _, tc := range tests {
		t.Run(tc.locale, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/search?q=zebra", nil)
			req.Header.Set("X-Test-User", "user1")
			req.Header.Set("X-Test-Locale", tc.locale)
			w := httptest.NewRecorder()
			f.srouter.ServeHTTP(w, req)
			body := w.Body.String()
			if !strings.Contains(body, tc.want) {
				t.Errorf("result lacks %q", tc.want)
			}
			if tc.locale != "en" && strings.Contains(body, "(no subject)") {
				t.Error("English placeholder shown")
			}
		})
	}
}
