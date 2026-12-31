//go:build integration

package integration

import (
	smtplib "net/smtp"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
)

// TestIMAPStoreKeepsBodySearchable pins that a flag or keyword change over IMAP
// leaves the message text in the search index. A keyword change used to index
// the message again with an empty body.
func TestIMAPStoreKeepsBodySearchable(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   imap.StoreFlags
	}{
		{"add keyword", imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{"$Forwarded"}}},
		{"replace with Seen only", imap.StoreFlags{Op: imap.StoreFlagsSet, Flags: []imap.Flag{imap.FlagSeen}}},
		{"add Seen", imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagSeen}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Server.Role = "dev"
			cfg.Server.BindAddr = "127.0.0.1"
			sharedAssignFreePorts(t, cfg)
			cfg.SMTP.Enabled = true
			cfg.IMAP.Enabled = true
			a, cancel, _ := sharedStartAgent(t, cfg)
			defer cancel()
			userID, err := auth.CreateUser(a, a.Metadata, "kw@localhost", "KW", "testpass", false)
			if err != nil {
				t.Fatal(err)
			}
			_ = a.Mailboxes.EnsureDefaultMailboxes(userID)
			time.Sleep(500 * time.Millisecond)
			msg := "From: s@example.com\r\nTo: kw@localhost\r\nSubject: Lunch\r\nMessage-Id: <kw1@example.com>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nthe pumpernickel is ready\r\n"
			if err := smtplib.SendMail(a.SMTP.MXAddr(), nil, "s@example.com", []string{"kw@localhost"}, []byte(msg)); err != nil {
				t.Fatal(err)
			}
			waitMailboxCount(a, userID, "INBOX", 1)
			a.Raft.FSM.WaitIdle(20 * time.Second)
			c, err := imapclient.DialInsecure(a.IMAP.PlainAddr(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.Login("kw@localhost", "testpass").Wait(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Select("INBOX", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			look := func(when string) {
				a.Raft.FSM.WaitIdle(20 * time.Second)
				w, err := a.Search.Search(userID, "pumpernickel", 10)
				s, err2 := a.Search.Search(userID, "lunch", 10)
				d, err3 := c.Search(&imap.SearchCriteria{Body: []string{"pumpernickel"}}, nil).Wait()
				n := -1
				if d != nil {
					n = len(d.AllSeqNums())
				}
				if len(w) != 1 || len(s) != 1 || n != 1 {
					t.Errorf("%s: web body hits=%d (%v) subject hits=%d (%v) IMAP BODY hits=%d (%v), want 1 each", when, len(w), err, len(s), err2, n, err3)
				}
			}
			look("before")
			if err := c.Store(imap.SeqSetNum(1), &tc.st, nil).Close(); err != nil {
				t.Fatal(err)
			}
			look("after STORE")
		})
	}
}
