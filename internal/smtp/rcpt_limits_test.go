package smtp

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	gosmtp "github.com/emersion/go-smtp"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// A connection that has had maxRefusedRcpts recipients refused gets a 421 and is
// closed, RSET or not; a new connection starts again.
func TestRefusedRecipientsCloseTheConnection(t *testing.T) {
	e := newGroupEnv(t, 0)
	e.b.hostedDomain = func(d string) bool { return d == "example.com" }
	addr := startSizedServer(t, e.b)
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }()
	c := gosmtp.NewClient(nc)
	mail := func() {
		t.Helper()
		if err := c.Mail("sender@remote.example", nil); err != nil {
			t.Fatal(err)
		}
	}
	mail()
	for i := range maxRefusedRcpts {
		if i == maxRefusedRcpts/2 {
			if err := c.Reset(); err != nil {
				t.Fatal(err)
			}
			mail()
		}
		if code := smtpCode(c.Rcpt(fmt.Sprintf("guess%d@example.com", i), nil)); code != 550 {
			t.Fatalf("guess %d = %d, want 550", i, code)
		}
	}
	// A real mailbox gets the same answer now, so the reply tells nothing.
	if code := smtpCode(c.Rcpt("m1@example.com", nil)); code != 421 {
		t.Fatalf("after the limit = %d, want 421", code)
	}
	_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if rest, err := io.ReadAll(nc); err != nil || len(rest) != 0 {
		t.Errorf("the server did not close after one 421: %q, %v", rest, err)
	}

	c2, err := gosmtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	if err := c2.Mail("sender@remote.example", nil); err != nil {
		t.Fatal(err)
	}
	if err := c2.Rcpt("m1@example.com", nil); err != nil {
		t.Errorf("a new connection from the same address: %v", err)
	}
}

// Signed-in users are held to the same limit, and only 550 counts.
func TestRefusedRecipientsCount(t *testing.T) {
	e := newGroupEnv(t, 0)
	e.b.hostedDomain = func(d string) bool { return d == "example.com" }
	s := e.submission()
	for range maxRefusedRcpts {
		if code := smtpCode(s.Rcpt("guess@example.com", nil)); code != 550 {
			t.Fatalf("code = %d, want 550", code)
		}
	}
	if code := smtpCode(s.Rcpt("m1@example.com", nil)); code != 421 {
		t.Errorf("signed in, after the limit = %d, want 421", code)
	}

	e.b.resolver = lookupFailedResolver{}
	s = e.mx()
	for range maxRefusedRcpts + 5 {
		if code := smtpCode(s.Rcpt("m1@example.com", nil)); code != 451 {
			t.Fatalf("a temporary failure counted: %d", code)
		}
	}
}

type lookupFailedResolver struct{}

func (lookupFailedResolver) ResolveRecipient(string) (string, error) {
	return "", errors.Join(store.ErrRecipientLookupFailed, io.EOF)
}

type countingGroups struct {
	GroupExpander
	n int
}

func (c *countingGroups) ExpandMembers(id string) (*bongov1.Group, []store.GroupMember, error) {
	c.n++
	return c.GroupExpander.ExpandMembers(id)
}

// An outside client can have a bounded number of groups expanded without
// sending a message; RSET does not start the count again, a delivery does.
func TestGroupLookupsWithoutAMessageAreBounded(t *testing.T) {
	e := newGroupEnv(t, 0)
	cg := &countingGroups{GroupExpander: e.b.groups}
	e.b.SetGroups(cg)
	s := e.mx()
	for i := range maxGroupLookups {
		if err := s.Rcpt("team@example.com", nil); err != nil {
			t.Fatalf("lookup %d: %v", i, err)
		}
		if i < maxGroupLookups-1 {
			s.Reset()
		}
	}
	if code := smtpCode(s.Rcpt("ops@example.com", nil)); code != 452 || cg.n != maxGroupLookups {
		t.Fatalf("over the limit: code %d after %d expansions, want 452 after %d", code, cg.n, maxGroupLookups)
	}
	if err := s.Rcpt("m4@example.com", nil); err != nil {
		t.Errorf("a direct recipient is refused too: %v", err)
	}
	if err := s.Data(strings.NewReader("Subject: x\r\n\r\nhello\r\n")); err != nil {
		t.Fatalf("DATA with the accepted recipients: %v", err)
	}
	s.Reset()
	if err := s.Rcpt("ops@example.com", nil); err != nil {
		t.Errorf("after a delivered message: %v", err)
	}

	in := e.submission()
	for i := range maxGroupLookups + 5 {
		if err := in.Rcpt("team@example.com", nil); err != nil {
			t.Fatalf("signed in, lookup %d: %v", i, err)
		}
	}
}
