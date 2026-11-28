package smtp

import (
	"errors"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/disclaimer"
	"github.com/bongo-project/bongo/internal/store"
)

const smtpDisc = "SMTP-DISCLAIMER-TEXT"

type fakeDisclaimers struct {
	plan  *store.DisclaimerPlan
	err   error
	calls int
}

func (f *fakeDisclaimers) Plan(userID string, hasExternal bool) (*store.DisclaimerPlan, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.plan != nil && !f.plan.AllRecipients && !hasExternal {
		return nil, nil
	}
	return f.plan, nil
}

func discSession(t *testing.T, b *Backend) *Session {
	t.Helper()
	s := &Session{backend: b, logger: b.logger, submission: true, authed: true, userID: "uid-alice@example.com"}
	if err := s.Mail("alice@example.com", nil); err != nil {
		t.Fatalf("Mail: %v", err)
	}
	return s
}

func discPlan(all bool) *store.DisclaimerPlan {
	return &store.DisclaimerPlan{Domain: "example.com", Text: disclaimer.Text{Plain: smtpDisc}, AllRecipients: all}
}

func blobsOf(t *testing.T, e *groupEnv) (relay string, local []string) {
	t.Helper()
	if len(e.relay.enqueued) != 1 {
		t.Fatalf("relay entries = %d", len(e.relay.enqueued))
	}
	relay = e.blob(t, e.relay.enqueued[0].BlobHash)
	seen := map[string]bool{}
	for _, env := range e.envelopes(t) {
		if !seen[env.BlobHash] {
			seen[env.BlobHash] = true
			local = append(local, e.blob(t, env.BlobHash))
		}
	}
	return relay, local
}

func TestSubmissionDisclaimerExternalOnlySplitsBlobs(t *testing.T) {
	e := newGroupEnv(t, 0)
	fd := &fakeDisclaimers{plan: discPlan(false)}
	e.b.SetDisclaimers(fd)
	s := e.submission()
	rcptAll(t, s, "team@example.com", "m4@example.com", "ext@external.example")
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	relay, local := blobsOf(t, e)
	if !strings.Contains(relay, smtpDisc) || !strings.Contains(relay, "X-Bongo-Disclaimer: example.com") {
		t.Errorf("relay blob lacks the disclaimer:\n%s", relay)
	}
	if strings.Contains(relay, "X-Bongo-Group") {
		t.Errorf("relay blob must not carry group ids:\n%s", relay)
	}
	if len(local) == 0 {
		t.Fatal("no local blobs")
	}
	for _, l := range local {
		if strings.Contains(l, smtpDisc) || strings.Contains(l, "X-Bongo-Disclaimer") {
			t.Errorf("local blob changed:\n%s", l)
		}
	}
	grouped := false
	for _, l := range local {
		grouped = grouped || strings.Contains(l, "X-Bongo-Group: "+gidA)
	}
	if !grouped {
		t.Error("group members lost the loop header")
	}
}

func TestSubmissionDisclaimerAllRecipients(t *testing.T) {
	e := newGroupEnv(t, 0)
	e.b.SetDisclaimers(&fakeDisclaimers{plan: discPlan(true)})
	s := e.submission()
	rcptAll(t, s, "team@example.com", "ext@external.example")
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	relay, local := blobsOf(t, e)
	if !strings.Contains(relay, smtpDisc) || strings.Contains(relay, "X-Bongo-Group") {
		t.Errorf("relay blob:\n%s", relay)
	}
	for _, l := range local {
		if !strings.Contains(l, smtpDisc) || !strings.Contains(l, "X-Bongo-Group: "+gidA) {
			t.Errorf("local blob needs the disclaimer and the group header:\n%s", l)
		}
	}
}

func TestSubmissionDisclaimerLocalOnlyOptionOnUnchanged(t *testing.T) {
	e := newGroupEnv(t, 0)
	e.b.SetDisclaimers(&fakeDisclaimers{plan: discPlan(false)})
	s := e.submission()
	rcptAll(t, s, "m1@example.com")
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	for _, env := range e.envelopes(t) {
		if strings.Contains(e.blob(t, env.BlobHash), smtpDisc) {
			t.Fatal("a message with no external recipient changed")
		}
	}
}

func TestMXTrafficNeverGetsDisclaimer(t *testing.T) {
	e := newGroupEnv(t, 0)
	fd := &fakeDisclaimers{plan: discPlan(true)}
	e.b.SetDisclaimers(fd)
	s := e.mx()
	s.from = "alice@example.com" // a forged sender in the hosted domain
	rcptAll(t, s, "m1@example.com")
	forged := "From: alice@example.com\r\nSubject: hi\r\n\r\nbody\r\n"
	if err := s.Data(strings.NewReader(forged)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	if fd.calls != 0 {
		t.Errorf("planner consulted %d times for MX traffic", fd.calls)
	}
	for _, env := range e.envelopes(t) {
		if b := e.blob(t, env.BlobHash); strings.Contains(b, smtpDisc) || strings.Contains(b, "X-Bongo-Disclaimer") {
			t.Fatalf("MX message changed:\n%s", b)
		}
	}
}

func TestSubmissionDisclaimerErrorsAre451(t *testing.T) {
	t.Run("policy read error", func(t *testing.T) {
		b, d, relay := testBackend()
		b.SetDisclaimers(&fakeDisclaimers{err: errors.New("pebble down")})
		s := discSession(t, b)
		if err := s.Rcpt("ext@external.example", nil); err != nil {
			t.Fatal(err)
		}
		if c := smtpCode(s.Data(strings.NewReader(authedMsg))); c != 451 {
			t.Fatalf("code = %d, want 451", c)
		}
		if d.stored != 0 || len(relay.enqueued) != 0 {
			t.Errorf("stored=%d queued=%d, want nothing", d.stored, len(relay.enqueued))
		}
	})
	t.Run("store error", func(t *testing.T) {
		b, d, relay := testBackend()
		b.SetDisclaimers(&fakeDisclaimers{plan: discPlan(false)})
		d.storeErr = errors.New("disk full")
		s := discSession(t, b)
		if err := s.Rcpt("ext@external.example", nil); err != nil {
			t.Fatal(err)
		}
		if c := smtpCode(s.Data(strings.NewReader(authedMsg))); c != 451 {
			t.Fatalf("code = %d, want 451", c)
		}
		if len(relay.enqueued) != 0 {
			t.Error("queued after a store failure")
		}
	})
}

func TestSubmissionNoPolicyKeepsStreamingPath(t *testing.T) {
	b, d, relay := testBackend()
	fd := &fakeDisclaimers{}
	b.SetDisclaimers(fd)
	s := discSession(t, b)
	if err := s.Rcpt("ext@external.example", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	if fd.calls != 1 || d.stored != 1 || len(relay.enqueued) != 1 {
		t.Errorf("calls=%d stored=%d queued=%d", fd.calls, d.stored, len(relay.enqueued))
	}
}
