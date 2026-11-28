package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/fetch"
	"github.com/bongo-project/bongo/internal/journal"
)

type fwJournaler struct {
	mu    sync.Mutex
	err   error
	calls []journal.Message
}

func (j *fwJournaler) Journal(_ context.Context, m journal.Message) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls = append(j.calls, m)
	return j.err
}

// A collected message is journaled as received by its user: no authenticated
// sender, the fetching user as the only recipient, before it is accepted.
func TestFetchJournalsBeforeAccepting(t *testing.T) {
	e := newFWEnv(t)
	j := &fwJournaler{}
	e.w.journaler = j
	a := e.addAcct()
	e.addMsgs(2, "x")
	e.pass()
	if e.deliver.count() != 2 || len(e.seen(a)) != 2 {
		t.Fatalf("imported %d, seen %d, want 2 each", e.deliver.count(), len(e.seen(a)))
	}
	if len(j.calls) != 2 {
		t.Fatalf("journaled %d messages, want 2", len(j.calls))
	}
	for _, m := range j.calls {
		if m.AuthUserID != "" || len(m.Local) != 1 || m.Local[0] != fwEmail || len(m.External) != 0 || m.BlobHash == "" {
			t.Errorf("message = %+v", m)
		}
	}
}

// A journal failure writes no seen record and accepts nothing, so the next
// run fetches the message again, and nothing is deleted on the remote.
func TestFetchJournalFailureLeavesNoSeenRecord(t *testing.T) {
	e := newFWEnv(t)
	j := &fwJournaler{err: errors.New("journal account missing")}
	e.w.journaler = j
	a := e.addAcct()
	e.addMsgs(2, "x")
	e.pass()
	if e.deliver.count() != 0 {
		t.Fatalf("%d messages accepted despite the journal failure", e.deliver.count())
	}
	if n := len(e.seen(a)); n != 0 {
		t.Fatalf("%d seen records, want none", n)
	}
	if len(e.remote.deleted) != 0 {
		t.Fatal("a remote message was deleted")
	}
	st := e.mustState(a)
	if st.LastError == "" || st.LastError == fetch.CodeQuotaExceeded {
		t.Errorf("last_error = %q, want the generic transient code", st.LastError)
	}
	// The next run, with the journal working again, imports both.
	j.err = nil
	e.advance(2 * time.Hour)
	e.pass()
	if e.deliver.count() != 2 || len(e.seen(a)) != 2 {
		t.Fatalf("after recovery: imported %d, seen %d", e.deliver.count(), len(e.seen(a)))
	}
}
