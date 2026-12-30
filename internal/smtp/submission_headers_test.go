package smtp

import (
	"io"
	netmail "net/mail"
	"strings"
	"testing"
	"time"
)

// captureDeliverer keeps the text of the last stored blob.
type captureDeliverer struct {
	*fakeSplitDeliverer
	stored string
}

func (c *captureDeliverer) StoreBlob(r io.Reader) (string, error) {
	b, err := io.ReadAll(r)
	c.stored = string(b)
	return "blobhash", err
}

func TestSubmissionAddsMissingDateAndMessageID(t *testing.T) {
	const from = "From: alice@example.com\r\n"
	for _, tc := range []struct {
		name, headers   string
		addDate, addMID bool
	}{
		{"both missing", from, true, true},
		{"date missing", from + "Message-ID: <a@b.example>\r\n", true, false},
		{"message-id missing", from + "Date: Wed, 30 Dec 2026 10:00:00 +0000\r\n", false, true},
		{"both present, other case", "date: x\r\nMESSAGE-id: <a@b.example>\r\n" + from, false, false},
		{"space before the colon", from + "Date : x\r\nMessage-ID : <a@b.example>\r\n", false, false},
		{"invalid values are kept", from + "Date: yesterday\r\nMessage-ID: none\r\n", false, false},
		{"named only in a folded line", from + "Subject: x\r\n Date: y\r\n\tMessage-ID: <a@b.example>\r\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, d, _ := newSendAsFixture(t).session(t)
			c := &captureDeliverer{fakeSplitDeliverer: d}
			s.backend.deliverer = c
			if err := s.Mail("alice@example.com", nil); err != nil {
				t.Fatal(err)
			}
			if err := s.Rcpt("friend@external.example", nil); err != nil {
				t.Fatal(err)
			}
			// The body names both fields: only the header block counts.
			orig := tc.headers + "\r\nDate: b\r\nMessage-ID: <b@b.example>\r\n"
			if err := s.Data(strings.NewReader(orig)); err != nil {
				t.Fatal(err)
			}
			prefix, ok := strings.CutSuffix(c.stored, orig)
			if !ok {
				t.Fatalf("the submitted text was changed:\n%s", c.stored)
			}
			msg, err := netmail.ReadMessage(strings.NewReader(prefix + "\r\n"))
			if err != nil {
				t.Fatalf("added header block: %v\n%s", err, prefix)
			}
			if got := msg.Header.Get("Date"); (got != "") != tc.addDate {
				t.Errorf("added Date = %q, want added %v", got, tc.addDate)
			} else if tc.addDate {
				if at, err := msg.Header.Date(); err != nil || time.Since(at).Abs() > time.Minute {
					t.Errorf("added Date %q is not now: %v", got, err)
				}
			}
			got := msg.Header.Get("Message-Id")
			if (got != "") != tc.addMID {
				t.Errorf("added Message-ID = %q, want added %v", got, tc.addMID)
			}
			if tc.addMID && (!strings.HasPrefix(got, "<") || !strings.HasSuffix(got, "@example.com>")) {
				t.Errorf("Message-ID %q does not use the From domain", got)
			}
		})
	}
}

func TestInboundMailGetsNoDateOrMessageID(t *testing.T) {
	b, d, _ := testBackend("alice@example.com")
	c := &captureDeliverer{fakeSplitDeliverer: d}
	b.deliverer = c
	s := &Session{backend: b, logger: b.logger}
	if err := s.Mail("someone@external.example", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Rcpt("alice@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Data(strings.NewReader("From: someone@external.example\r\n\r\nbody")); err != nil {
		t.Fatal(err)
	}
	if low := strings.ToLower(c.stored); c.stored == "" || strings.Contains(low, "message-id:") || strings.Contains(low, "\ndate:") {
		t.Errorf("mail from another server was completed:\n%s", c.stored)
	}
}

func TestMissingMessageIDFallsBackToTheHostname(t *testing.T) {
	b, _, _ := testBackend("alice@example.com")
	b.hostname = "mail.example.org"
	s := &Session{backend: b, logger: b.logger}
	got := s.missingHeaders(nil, netmail.Header{"From": {"alice@b\u00fccher.example"}})
	if !strings.HasSuffix(got, "@mail.example.org>\r\n") {
		t.Errorf("added fields = %q, want the server's host name", got)
	}
}
