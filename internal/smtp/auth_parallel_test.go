package smtp

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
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

// Connections that send AUTH at the same moment share one budget of guesses.
func TestAuthParallelGuessesShareTheBudget(t *testing.T) {
	a := &slowRefusal{}
	b := throttleTestBackend(nil)
	b.auth = a
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() { _ = newSessionForIP(b, "203.0.113.30").AuthPlain("victim@example.com", "guess") })
	}
	wg.Wait()
	if n := a.checks.Load(); n != maxAuthFailures {
		t.Fatalf("%d passwords checked, want %d", n, maxAuthFailures)
	}
}

func TestInboundRateLimiterGroupsIPv6(t *testing.T) {
	rl := newInboundRateLimiter(2)
	if !rl.Allow("2001:db8:1:1::1") || !rl.Allow("2001:db8:1:1::2") {
		t.Fatal("refused under the limit")
	}
	if rl.Allow("2001:db8:1:1::3") {
		t.Error("a new address of the same /64 got a fresh limit")
	}
	allowed := 2
	for i := range 40 {
		if rl.Allow("2001:db8:1:" + string(rune('a'+i%6)) + string(rune('0'+i/6)) + "::1") {
			allowed++
		}
	}
	if allowed != 16 {
		t.Errorf("one /48 got %d messages through, want 16", allowed)
	}
}

func TestFanoutKeyGroupsIPv6(t *testing.T) {
	b := throttleTestBackend(nil)
	a, c := newSessionForIP(b, "2001:db8:1:1::1"), newSessionForIP(b, "2001:db8:1:1::2")
	if a.fanoutKey() != c.fanoutKey() {
		t.Errorf("two addresses of one /64 have the keys %q and %q", a.fanoutKey(), c.fanoutKey())
	}
	if a.fanoutSite() == "" || newSessionForIP(b, "203.0.113.1").fanoutSite() != "" {
		t.Error("the site key is for IPv6 only")
	}
}
