//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	smtplib "net/smtp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/config"
)

var messageIDHeader = regexp.MustCompile(`(?mi)^message-id:\s*(<[^>]+>)`)

// imapMessages returns Message-ID -> full message bytes of a folder.
func imapMessages(t *testing.T, c *imapclient.Client, folder string) map[string]string {
	t.Helper()
	sel, err := c.Select(folder, nil).Wait()
	if err != nil {
		t.Fatalf("SELECT %q: %v", folder, err)
	}
	out := map[string]string{}
	if sel.NumMessages == 0 {
		return out
	}
	section := &imap.FetchItemBodySection{Peek: true}
	res, err := c.Fetch(imap.SeqSet{{Start: 1, Stop: 0}}, &imap.FetchOptions{Envelope: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		t.Fatalf("FETCH %q: %v", folder, err)
	}
	for _, m := range res {
		body := string(m.FindBodySection(section))
		match := messageIDHeader.FindStringSubmatch(body)
		if match == nil {
			t.Fatalf("%q: a message has no Message-ID header", folder)
		}
		out[match[1]] = body
	}
	if len(out) != int(sel.NumMessages) {
		t.Fatalf("%q: %d messages but %d distinct Message-IDs", folder, sel.NumMessages, len(out))
	}
	return out
}

func imapWaitCount(t *testing.T, c *imapclient.Client, folder string, n int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		sel, err := c.Select(folder, nil).Wait()
		if err == nil && int(sel.NumMessages) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q never reached %d messages", folder, n)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func imapDeleteMessage(t *testing.T, c *imapclient.Client, folder string, seq uint32) {
	t.Helper()
	if _, err := c.Select(folder, nil).Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Store(imap.SeqSet{{Start: seq, Stop: seq}}, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}, Silent: true}, nil).Collect(); err != nil {
		t.Fatal(err)
	}
	if err := c.Expunge().Close(); err != nil {
		t.Fatal(err)
	}
}

// TestRestoreEndToEnd backs an account up, deletes messages and a folder, then
// restores through the control listener and compares what IMAP serves: count,
// Message-ID and bytes. Replace mode then rolls a folder back.
func TestRestoreEndToEnd(t *testing.T) {
	cfg := config.Defaults()
	cfg.Web.SessionSecret = internalRoutesSecret
	cfg.Server.Role = "dev"
	cfg.Server.BindAddr = "127.0.0.1"
	sharedAssignFreePorts(t, cfg)
	cfg.SMTP.Enabled = true
	cfg.IMAP.Enabled = true
	a, cancel, _ := sharedStartAgent(t, cfg)
	defer cancel()
	control := "http://" + cfg.Server.ControlAddr

	const address = "restore@localhost"
	userID, err := auth.CreateUser(a, a.Metadata, address, "Restore Test", "testpass", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Mailboxes.EnsureDefaultMailboxes(userID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)

	msg := func(id int) string {
		return "From: sender@example.com\r\nTo: " + address + "\r\nSubject: restore " + strconv.Itoa(id) +
			"\r\nMessage-Id: <restore-" + strconv.Itoa(id) + "@example.com>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nbody " + strconv.Itoa(id) + "\r\n"
	}
	for i := 1; i <= 3; i++ {
		if err := smtplib.SendMail(a.SMTP.MXAddr(), nil, "sender@example.com", []string{address}, []byte(msg(i))); err != nil {
			t.Fatal(err)
		}
	}
	c, err := imapclient.DialInsecure(a.IMAP.PlainAddr(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Login(address, "testpass").Wait(); err != nil {
		t.Fatal(err)
	}
	imapWaitCount(t, c, "INBOX", 3)
	if err := c.Create("Projects", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	proj := msg(4)
	ap := c.Append("Projects", int64(len(proj)), nil)
	if _, err := ap.Write([]byte(proj)); err != nil {
		t.Fatal(err)
	}
	if err := ap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ap.Wait(); err != nil {
		t.Fatal(err)
	}
	wantInbox, wantProjects := imapMessages(t, c, "INBOX"), imapMessages(t, c, "Projects")
	if len(wantInbox) != 3 || len(wantProjects) != 1 {
		t.Fatalf("seed: %d and %d messages", len(wantInbox), len(wantProjects))
	}

	dir := filepath.Join(t.TempDir(), "bk")
	if status, body := postSigned(t, control+"/internal/backup/user", map[string]any{"address": address, "dir": dir}, true); status != http.StatusOK {
		t.Fatalf("backup: %d %s", status, body)
	}

	// Lose two inbox messages and the whole Projects folder.
	imapDeleteMessage(t, c, "INBOX", 1)
	imapDeleteMessage(t, c, "INBOX", 1)
	if err := c.Delete("Projects").Wait(); err != nil {
		t.Fatal(err)
	}

	restore := func(req map[string]any) (int, backup.RestoreResult) {
		req["address"], req["dir"] = address, dir
		status, body := postSigned(t, control+"/internal/backup/restore", req, true)
		var res backup.RestoreResult
		if err := json.Unmarshal(body, &res); err != nil && status == http.StatusOK {
			t.Fatalf("restore body: %v %s", err, body)
		}
		return status, res
	}
	if got, _ := postSigned(t, control+"/internal/backup/restore", map[string]any{"address": address, "dir": dir}, false); got != http.StatusUnauthorized {
		t.Errorf("unsigned restore = %d, want 401", got)
	}
	if got, _ := postSigned(t, "http://127.0.0.1:"+strconv.Itoa(cfg.Web.Port)+"/internal/backup/restore", map[string]any{"address": address, "dir": dir}, true); got != http.StatusNotFound {
		t.Errorf("restore on the public listener = %d, want 404", got)
	}

	status, res := restore(map[string]any{})
	if status != http.StatusOK || !res.Complete {
		t.Fatalf("restore: %d %+v", status, res)
	}
	targets := map[string]string{}
	for _, mb := range res.Mailboxes {
		targets[mb.Source] = mb.Target
	}
	for src, want := range map[string]map[string]string{"INBOX": wantInbox, "Projects": wantProjects} {
		got := imapMessages(t, c, targets[src])
		if len(got) != len(want) {
			t.Errorf("%s: %d messages restored, want %d", src, len(got), len(want))
		}
		for id, body := range want {
			if got[id] != body {
				t.Errorf("%s: message %s differs after restore", src, id)
			}
		}
	}
	// A second run finds everything in place.
	status, again := restore(map[string]any{"at": res.Run})
	if status != http.StatusOK {
		t.Fatalf("rerun: %d", status)
	}
	for _, mb := range again.Mailboxes {
		if mb.Restored != 0 {
			t.Errorf("rerun restored %d into %s", mb.Restored, mb.Target)
		}
	}
	if got := imapMessages(t, c, targets["INBOX"]); len(got) != 3 {
		t.Errorf("rerun left %d messages, want 3 (duplicates?)", len(got))
	}

	// Replace: INBOX holds one of the three and a message that arrived later.
	if err := smtplib.SendMail(a.SMTP.MXAddr(), nil, "sender@example.com", []string{address}, []byte(msg(9))); err != nil {
		t.Fatal(err)
	}
	imapWaitCount(t, c, "INBOX", 2)
	before := countRunFiles(t, filepath.Join(dir, "users", userID), "manifest-")
	status, rep := restore(map[string]any{"mode": "replace", "mailbox": "INBOX", "at": res.Run})
	if status != http.StatusOK || !rep.Complete || rep.SafetyBackup == "" {
		t.Fatalf("replace: %d %+v", status, rep)
	}
	if after := countRunFiles(t, filepath.Join(dir, "users", userID), "manifest-"); after != before+1 {
		t.Errorf("manifests %d -> %d, want one safety run", before, after)
	}
	got := imapMessages(t, c, "INBOX")
	ids := make([]string, 0, len(got))
	for id := range got {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var wantIDs []string
	for id := range wantInbox {
		wantIDs = append(wantIDs, id)
	}
	slices.Sort(wantIDs)
	if !slices.Equal(ids, wantIDs) {
		t.Errorf("INBOX after rollback = %v, want %v", ids, wantIDs)
	}
	for id, body := range wantInbox {
		if got[id] != body {
			t.Errorf("rolled-back message %s differs", id)
		}
	}

	// Refusals through the route.
	if st, _ := restore(map[string]any{"mode": "wipe"}); st != http.StatusBadRequest {
		t.Errorf("bad mode = %d, want 400", st)
	}
	if status, body := postSigned(t, control+"/internal/backup/restore", map[string]any{"address": "ghost@localhost", "dir": dir}, true); status != http.StatusNotFound || !strings.Contains(string(body), "does not exist") {
		t.Errorf("missing account = %d %s", status, body)
	}
	if st, body := postSigned(t, control+"/internal/backup/runs", map[string]any{"address": address, "dir": dir}, true); st != http.StatusOK || !strings.Contains(string(body), fmt.Sprintf("%q", rep.SafetyBackup)) {
		t.Errorf("runs = %d %s", st, body)
	}
}

func countRunFiles(t *testing.T, dir, prefix string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), prefix) {
			n++
		}
	}
	return n
}
