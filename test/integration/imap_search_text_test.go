//go:build integration

package integration

import (
	"slices"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
)

// TestIMAPSearchTextIsNotQuerySyntax drives UID SEARCH TEXT with a colon, which
// the query-string parser used to reject, through a real IMAP session.
func TestIMAPSearchTextIsNotQuerySyntax(t *testing.T) {
	cfg := config.Defaults()
	cfg.Server.Role = "dev"
	cfg.Server.BindAddr = "127.0.0.1"
	sharedAssignFreePorts(t, cfg)
	cfg.IMAP.Enabled = true

	a, cancel, _ := sharedStartAgent(t, cfg)
	defer cancel()

	userID, err := auth.CreateUser(a, a.Metadata, "textsearch@localhost", "Text Search", "testpass", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := a.Mailboxes.EnsureDefaultMailboxes(userID); err != nil {
		t.Fatalf("EnsureDefaultMailboxes: %v", err)
	}

	client, err := imapclient.DialInsecure(a.IMAP.PlainAddr(), nil)
	if err != nil {
		t.Fatalf("IMAP dial: %v", err)
	}
	defer client.Close()
	if err := client.Login("textsearch@localhost", "testpass").Wait(); err != nil {
		t.Fatalf("LOGIN: %v", err)
	}

	appendMsg := func(subject, id string) imap.UID {
		raw := "From: sender@example.com\r\nTo: textsearch@localhost\r\n" +
			"Subject: " + subject + "\r\nMessage-Id: <" + id + "@example.com>\r\n" +
			"Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n\r\nbody text\r\n"
		cmd := client.Append("INBOX", int64(len(raw)), nil)
		if _, err := cmd.Write([]byte(raw)); err != nil {
			t.Fatalf("APPEND write: %v", err)
		}
		if err := cmd.Close(); err != nil {
			t.Fatalf("APPEND close: %v", err)
		}
		data, err := cmd.Wait()
		if err != nil {
			t.Fatalf("APPEND: %v", err)
		}
		return data.UID
	}
	uidA := appendMsg("Report Domain: nectvia.work", "text-a")
	uidC := appendMsg("Weekly report", "text-c")

	if _, err := client.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT: %v", err)
	}

	search := func(c *imap.SearchCriteria) ([]imap.UID, error) {
		d, err := client.UIDSearch(c, nil).Wait()
		if err != nil {
			return nil, err
		}
		return d.AllUIDs(), nil
	}

	// The indexer is asynchronous: poll until A is found, fail only at the deadline.
	cases := []struct {
		name string
		crit *imap.SearchCriteria
	}{
		{"colon", &imap.SearchCriteria{Text: []string{"Report Domain:"}}},
		// Words in another order only match through the index (all-words); the
		// in-memory fallback used when the index query fails is a substring match.
		{"colon, words reordered", &imap.SearchCriteria{Text: []string{"Domain: Report"}}},
		{"colon with date", &imap.SearchCriteria{
			Text:  []string{"Report Domain:"},
			Since: time.Now().AddDate(0, 0, -2),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deadline := time.Now().Add(15 * time.Second)
			var uids []imap.UID
			for {
				var err error
				uids, err = search(tc.crit)
				if err != nil {
					t.Fatalf("UID SEARCH answered an error: %v", err)
				}
				if slices.Contains(uids, uidA) || time.Now().After(deadline) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !slices.Contains(uids, uidA) {
				t.Fatalf("UID SEARCH %s = %v, want it to contain A (%d)", tc.name, uids, uidA)
			}
			if slices.Contains(uids, uidC) {
				t.Errorf("UID SEARCH %s = %v, must not contain C (%d)", tc.name, uids, uidC)
			}
		})
	}
}
