package smtp

import (
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/bongo-project/bongo/internal/disclaimer"
	"github.com/bongo-project/bongo/internal/observability"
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

var skipReasons = []string{
	disclaimer.ReasonSigned, disclaimer.ReasonEncrypted, disclaimer.ReasonInlinePGP,
	disclaimer.ReasonUnparseable, disclaimer.ReasonMarked,
}

func skippedCounts() map[string]float64 {
	m := map[string]float64{}
	for _, r := range skipReasons {
		m[r] = testutil.ToFloat64(observability.DisclaimerSkippedTotal.WithLabelValues(r))
	}
	return m
}

// Not parallel: the counters are process-global and the test reads deltas.
func TestSubmissionDisclaimerSkipMetric(t *testing.T) {
	const h = "From: alice@example.com\r\nTo: ext@external.example\r\nSubject: hi\r\nMIME-Version: 1.0\r\n"
	tests := []struct{ name, body, reason string }{
		{"signed", h + "Content-Type: multipart/signed; boundary=\"s\"; protocol=\"application/pgp-signature\"\r\n\r\n--s\r\nContent-Type: text/plain\r\n\r\nbody\r\n--s\r\nContent-Type: application/pgp-signature\r\n\r\nsig\r\n--s--\r\n", disclaimer.ReasonSigned},
		{"pkcs7 signature", h + "Content-Type: application/pkcs7-mime; smime-type=signed-data\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n", disclaimer.ReasonSigned},
		{"pkcs7 enveloped", h + "Content-Type: application/x-pkcs7-mime; smime-type=enveloped-data\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n", disclaimer.ReasonEncrypted},
		{"encrypted", h + "Content-Type: multipart/encrypted; boundary=\"e\"; protocol=\"application/pgp-encrypted\"\r\n\r\n--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--e--\r\n", disclaimer.ReasonEncrypted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newGroupEnv(t, 0)
			e.b.SetDisclaimers(&fakeDisclaimers{plan: discPlan(false)})
			s := e.submission()
			rcptAll(t, s, "ext@external.example")
			before := skippedCounts()
			applied := testutil.ToFloat64(observability.DisclaimerAppliedTotal)
			if err := s.Data(strings.NewReader(tt.body)); err != nil {
				t.Fatalf("Data: %v", err)
			}
			after := skippedCounts()
			var total float64
			for _, r := range skipReasons {
				d := after[r] - before[r]
				total += d
				if r == tt.reason && d != 1 {
					t.Errorf("reason %q delta = %v, want 1", r, d)
				}
			}
			if total != 1 {
				t.Errorf("total skipped delta = %v, want 1 (%v -> %v)", total, before, after)
			}
			if d := testutil.ToFloat64(observability.DisclaimerAppliedTotal) - applied; d != 0 {
				t.Errorf("applied delta = %v, want 0", d)
			}
			relay, _ := blobsOf(t, e)
			if strings.Contains(relay, smtpDisc) || strings.Contains(relay, "X-Bongo-Disclaimer") {
				t.Errorf("skipped message was changed:\n%s", relay)
			}
		})
	}
}

func TestSubmissionDisclaimerAppliedIsNotCountedAsSkipped(t *testing.T) {
	e := newGroupEnv(t, 0)
	e.b.SetDisclaimers(&fakeDisclaimers{plan: discPlan(false)})
	s := e.submission()
	rcptAll(t, s, "ext@external.example")
	before := skippedCounts()
	applied := testutil.ToFloat64(observability.DisclaimerAppliedTotal)
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	for r, v := range skippedCounts() {
		if v != before[r] {
			t.Errorf("skipped %q moved by %v", r, v-before[r])
		}
	}
	if d := testutil.ToFloat64(observability.DisclaimerAppliedTotal) - applied; d != 1 {
		t.Errorf("applied delta = %v, want 1", d)
	}
	relay, _ := blobsOf(t, e)
	if !strings.Contains(relay, smtpDisc) {
		t.Errorf("relay lacks the disclaimer:\n%s", relay)
	}
}
