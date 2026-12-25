package imap

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/authlimit"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

type slowRefusal struct {
	profileAuthenticator
	checks atomic.Int32
}

func (a *slowRefusal) AuthenticateProtocol(string, string, string) (string, *bongov1.UserProfile, string, error) {
	a.checks.Add(1)
	time.Sleep(20 * time.Millisecond)
	return "", nil, "", auth.ErrBadCredentials
}

// Connections that send LOGIN at the same moment share one budget of guesses.
func TestLoginParallelGuessesShareTheBudget(t *testing.T) {
	a, lim := &slowRefusal{}, authlimit.New(imapMaxAuthFailures, time.Minute)
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() { _ = newThrottleSession(a, lim, "203.0.113.30").Login("victim@example.com", "guess") })
	}
	wg.Wait()
	if n := a.checks.Load(); n != imapMaxAuthFailures {
		t.Fatalf("%d passwords checked, want %d", n, imapMaxAuthFailures)
	}
}
