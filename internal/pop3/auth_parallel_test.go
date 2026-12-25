package pop3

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
	authenticator
	checks atomic.Int32
}

func (a *slowRefusal) AuthenticateProtocol(string, string, string) (string, *bongov1.UserProfile, string, error) {
	a.checks.Add(1)
	time.Sleep(20 * time.Millisecond)
	return "", nil, "", auth.ErrBadCredentials
}

// Connections that send PASS at the same moment share one budget of guesses.
func TestPassParallelGuessesShareTheBudget(t *testing.T) {
	a, lim := &slowRefusal{}, authlimit.New(pop3MaxAuthFailures, time.Minute)
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() { passAttempt(t, a, nil, lim, "victim@example.com", "guess") })
	}
	wg.Wait()
	if n := a.checks.Load(); n != pop3MaxAuthFailures {
		t.Fatalf("%d passwords checked, want %d", n, pop3MaxAuthFailures)
	}
}
