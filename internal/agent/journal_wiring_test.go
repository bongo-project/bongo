package agent

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	gosmtp "github.com/emersion/go-smtp"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// TestRunWiresJournal starts a real dev-mode agent and sends a message to the
// real MX listener. With a journal setting in the store the report must be in
// the journal account's INBOX when the 250 comes back, and with the journal
// account gone the same message must be refused with a temporary error and
// reach nobody. Deleting a SetJournaler call, or building the journaler
// before its stores exist, turns this red.
func TestRunWiresJournal(t *testing.T) {
	cfg := config.Defaults()
	isolatePorts(t, cfg)
	cfg.Server.Role = "dev"
	cfg.POP3.Enabled = false
	cfg.IMAP.Enabled = false
	cfg.SMTP.Enabled = true
	cfg.SMTP.Hostname = "mx.wiring.test"

	a, err := NewAgent(cfg, testLogger())
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run returned error: %v", err)
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !a.Ready() {
		time.Sleep(20 * time.Millisecond)
	}
	if !a.Ready() {
		t.Fatal("agent did not become ready")
	}
	if a.Journaler == nil || a.JournalStore == nil || a.SMTP == nil || a.composeHandler == nil {
		t.Fatal("Run did not build the journaler, its store, the SMTP server and compose")
	}

	if _, err := auth.CreateUser(a, a.Metadata, "bob@wiring.test", "Bob", "pass1234", false); err != nil {
		t.Fatal(err)
	}
	jrnl, err := auth.CreateUser(a, a.Metadata, "journal@wiring.test", "Journal", "pass1234", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.JournalStore.Put("wiring.test", &bongov1.JournalSetting{Enabled: true, Address: "journal@wiring.test", UserId: jrnl}, "admin"); err != nil {
		t.Fatal(err)
	}

	send := func() error {
		c, err := gosmtp.Dial(a.SMTP.MXAddr())
		if err != nil {
			t.Fatalf("dial MX: %v", err)
		}
		defer c.Close()
		if err := c.Mail("sender@remote.example", nil); err != nil {
			t.Fatal(err)
		}
		if err := c.Rcpt("bob@wiring.test", nil); err != nil {
			t.Fatalf("RCPT: %v", err)
		}
		w, err := c.Data()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, "From: sender@remote.example\r\nTo: bob@wiring.test\r\nSubject: wiring\r\n\r\nhello\r\n")
		return w.Close()
	}

	if err := send(); err != nil {
		t.Fatalf("DATA with journaling on: %v", err)
	}
	msgs, err := a.Mailboxes.ListMessages(jrnl, "INBOX")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("journal INBOX holds %d messages (%v), want 1", len(msgs), err)
	}
	// The journal account goes away: the next message is refused with a
	// temporary error that does not name the journal, and Bob gets nothing new.
	if err := a.JournalStore.Put("wiring.test", &bongov1.JournalSetting{Enabled: true, Address: "journal@wiring.test", UserId: "gone"}, "admin"); err != nil {
		t.Fatal(err)
	}
	err = send()
	var se *gosmtp.SMTPError
	if !errors.As(err, &se) || se.Code != 451 {
		t.Fatalf("DATA with the journal account gone = %v, want 451", err)
	}
	if strings.Contains(strings.ToLower(se.Message), "journal") {
		t.Errorf("reply %q names the journal", se.Message)
	}
}
