package smtp

import (
	"context"
	"errors"
	"strings"
	"testing"

	gosmtp "github.com/emersion/go-smtp"

	"github.com/bongo-project/bongo/internal/journal"
)

type fakeJournaler struct {
	calls []journal.Message
	err   error
}

func (f *fakeJournaler) Journal(_ context.Context, m journal.Message) error {
	f.calls = append(f.calls, m)
	return f.err
}

func journalSession(t *testing.T, j *fakeJournaler) (*Session, *fakeSplitDeliverer, *fakeRelayQueue) {
	t.Helper()
	b, d, q := testBackend("staff@example.com", "alice@example.com")
	b.SetJournaler(j)
	s := &Session{backend: b, logger: b.logger, submission: true, authed: true, userID: "uid-alice@example.com"}
	if err := s.Mail("alice@example.com", nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"staff@example.com", "outsider@example.net"} {
		if err := s.Rcpt(r, nil); err != nil {
			t.Fatalf("Rcpt %s: %v", r, err)
		}
	}
	return s, d, q
}

func TestDataJournalsOnceForLocalAndExternal(t *testing.T) {
	j := &fakeJournaler{}
	s, d, q := journalSession(t, j)
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	if len(j.calls) != 1 {
		t.Fatalf("journaler called %d times, want 1", len(j.calls))
	}
	m := j.calls[0]
	if m.AuthUserID != "uid-alice@example.com" || m.EnvelopeSender != "alice@example.com" {
		t.Errorf("sender %q / %q", m.AuthUserID, m.EnvelopeSender)
	}
	if len(m.Local) != 1 || m.Local[0] != "staff@example.com" || len(m.External) != 1 || m.External[0] != "outsider@example.net" {
		t.Errorf("recipients local=%v external=%v", m.Local, m.External)
	}
	if m.BlobHash != "blobhash" {
		t.Errorf("blob %q", m.BlobHash)
	}
	if len(d.localCalls) != 1 || len(q.enqueued) != 1 {
		t.Errorf("enqueued local=%d relay=%d", len(d.localCalls), len(q.enqueued))
	}
}

func TestDataJournalFailureIsGeneric451AndEnqueuesNothing(t *testing.T) {
	j := &fakeJournaler{err: errors.New("journal account missing: secret detail")}
	s, d, q := journalSession(t, j)
	err := s.Data(strings.NewReader(authedMsg))
	var se *gosmtp.SMTPError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want *SMTPError", err)
	}
	if se.Code != 451 || se.EnhancedCode != (gosmtp.EnhancedCode{4, 3, 0}) {
		t.Errorf("status = %d %v, want 451 4.3.0", se.Code, se.EnhancedCode)
	}
	if strings.Contains(strings.ToLower(se.Message), "journal") || strings.Contains(se.Message, "secret") {
		t.Errorf("reply %q reveals journaling", se.Message)
	}
	if len(d.localCalls) != 0 || len(q.enqueued) != 0 {
		t.Errorf("nothing may be enqueued: local=%d relay=%d", len(d.localCalls), len(q.enqueued))
	}
}

func TestDataWithoutJournalerJournalsNothing(t *testing.T) {
	b, d, _ := testBackend("staff@example.com", "alice@example.com")
	s := &Session{backend: b, logger: b.logger, submission: true, authed: true, userID: "uid-alice@example.com"}
	_ = s.Mail("alice@example.com", nil)
	_ = s.Rcpt("staff@example.com", nil)
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatal(err)
	}
	if len(d.localCalls) != 1 {
		t.Fatalf("local deliveries %d", len(d.localCalls))
	}
}

func TestDataUnauthenticatedInboundHasNoSender(t *testing.T) {
	j := &fakeJournaler{}
	b, _, _ := testBackend("staff@example.com")
	b.SetJournaler(j)
	s := &Session{backend: b, logger: b.logger}
	_ = s.Mail("journal@example.com", nil) // forged
	if err := s.Rcpt("staff@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Data(strings.NewReader("From: x@y.example\r\n\r\nbody")); err != nil {
		t.Fatal(err)
	}
	if len(j.calls) != 1 || j.calls[0].AuthUserID != "" {
		t.Fatalf("calls %+v", j.calls)
	}
}
