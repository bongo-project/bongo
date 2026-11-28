package smtp

import (
	"strings"
	"testing"
)

// The journal copy is the message as sent: with a disclaimer it is the
// disclaimed relay copy, never the group-stamped local one, and with the
// disclaimer on every copy and no relay recipient it still carries no loop
// header.
func TestSubmissionJournalCarriesTheDisclaimedMessage(t *testing.T) {
	tests := []struct {
		name  string
		all   bool
		rcpts []string
	}{
		{"external only, mixed recipients", false, []string{"team@example.com", "ext@external.example"}},
		{"all recipients, local only", true, []string{"team@example.com"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newGroupEnv(t, 0)
			e.b.SetDisclaimers(&fakeDisclaimers{plan: discPlan(tc.all)})
			j := &fakeJournaler{}
			e.b.SetJournaler(j)
			s := e.submission()
			rcptAll(t, s, tc.rcpts...)
			if err := s.Data(strings.NewReader(authedMsg)); err != nil {
				t.Fatalf("Data: %v", err)
			}
			if len(j.calls) != 1 {
				t.Fatalf("journal calls = %d, want 1", len(j.calls))
			}
			got := e.blob(t, j.calls[0].BlobHash)
			if !strings.Contains(got, smtpDisc) {
				t.Errorf("journal copy lacks the disclaimer:\n%s", got)
			}
			if strings.Contains(got, "X-Bongo-Group") {
				t.Errorf("journal copy carries the group loop header:\n%s", got)
			}
		})
	}
}

// Without a disclaimer and with no relay recipient the members' copy carries
// the loop header, and the journal copy still does not.
func TestSubmissionJournalLocalGroupCopyUnstamped(t *testing.T) {
	e := newGroupEnv(t, 0)
	j := &fakeJournaler{}
	e.b.SetJournaler(j)
	s := e.submission()
	rcptAll(t, s, "team@example.com")
	if err := s.Data(strings.NewReader(authedMsg)); err != nil {
		t.Fatalf("Data: %v", err)
	}
	if len(j.calls) != 1 {
		t.Fatalf("journal calls = %d, want 1", len(j.calls))
	}
	if got := e.blob(t, j.calls[0].BlobHash); strings.Contains(got, "X-Bongo-Group") {
		t.Errorf("journal copy carries the group loop header:\n%s", got)
	}
	stamped := false
	for _, env := range e.envelopes(t) {
		stamped = stamped || strings.Contains(e.blob(t, env.BlobHash), "X-Bongo-Group: "+gidA)
	}
	if !stamped {
		t.Error("group members lost the loop header")
	}
}
