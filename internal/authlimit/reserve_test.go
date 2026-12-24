package authlimit

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReserveBoundsParallelGuesses(t *testing.T) {
	const limit = 5
	l := New(limit, time.Hour)
	var checked, blocked atomic.Int32
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			release, err := l.Reserve("203.0.113.1")
			if err != nil {
				if errors.Is(err, ErrBlocked) {
					blocked.Add(1)
				}
				return
			}
			defer release()
			checked.Add(1)
			time.Sleep(5 * time.Millisecond) // the password check
			l.Fail("203.0.113.1", "victim@example.com")
		})
	}
	wg.Wait()
	if checked.Load() != limit || blocked.Load() != 60-limit {
		t.Fatalf("%d checked and %d blocked, want %d and %d", checked.Load(), blocked.Load(), limit, 60-limit)
	}
}

// A mail client that opens many connections at once has the right password on
// all of them: they wait for each other and none is refused.
func TestReserveLetsParallelSuccessesThrough(t *testing.T) {
	l := New(2, time.Hour)
	var wg sync.WaitGroup
	var refused atomic.Int32
	for range 40 {
		wg.Go(func() {
			release, err := l.Reserve("203.0.113.1")
			if err != nil {
				refused.Add(1)
				return
			}
			defer release()
			time.Sleep(time.Millisecond)
			l.Succeed("203.0.113.1", "me@example.com")
		})
	}
	wg.Wait()
	if refused.Load() != 0 {
		t.Fatalf("%d good logins refused", refused.Load())
	}
	if len(l.entries) != 0 {
		t.Fatalf("%d entries left", len(l.entries))
	}
}

func TestReserveBusyIsNotBlocked(t *testing.T) {
	l := New(1, time.Hour)
	l.wait = 10 * time.Millisecond
	release, err := l.Reserve("k")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve("k"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second attempt: %v, want ErrBusy", err)
	}
	release()
	release() // a second call must not free somebody else's place
	r2, err := l.Reserve("k")
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	release()
	if _, err := l.Reserve("k"); !errors.Is(err, ErrBusy) {
		t.Fatalf("after a double release: %v, want ErrBusy", err)
	}
	r2()
}

// Two keys are taken together or not at all.
func TestReserveTwoKeys(t *testing.T) {
	l := New(1, time.Hour)
	l.Record("cal")
	if _, err := l.Reserve("ip", "cal"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("got %v, want ErrBlocked", err)
	}
	r, err := l.Reserve("ip")
	if err != nil {
		t.Fatalf("the refused reservation kept a place: %v", err)
	}
	r()
}

func TestWindowEndsWhileAttemptRuns(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := New(2, time.Minute)
	l.nowFn = func() time.Time { return now }
	l.Record("k")
	release, err := l.Reserve("k")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	l.dropExpired()
	if l.Record("k") {
		t.Fatal("an old failure counted in the new window")
	}
	release()
	if !l.Record("k") {
		t.Fatal("the failure of the new window was lost")
	}
}

func TestIPv6CountsByNetwork(t *testing.T) {
	l := New(5, time.Hour)
	for i := range 5 {
		l.Fail(fmt.Sprintf("2001:db8:1:1::%x", i+1), "victim@example.com")
	}
	if !l.Blocked("2001:db8:1:1:ffff::1") {
		t.Error("a new address of the same /64 has a fresh budget")
	}
	if l.Blocked("2001:db8:1:2::1") {
		t.Error("the next /64 is blocked too early")
	}
	for i := range 0x40 {
		l.Fail(fmt.Sprintf("2001:db8:1:%x::1", i+0x10), "victim@example.com")
	}
	if !l.Blocked("2001:db8:1:ffff::1") {
		t.Error("a /48 has no budget of its own")
	}
	if l.Blocked("2001:db8:2:1::1") {
		t.Error("another site is blocked")
	}
	// Success from another address of the /64 forgives the own failures.
	m := New(3, time.Hour)
	m.Fail("2001:db8::1", "me@example.com")
	m.Fail("2001:db8::2", "me@example.com")
	m.Succeed("2001:db8::3", "me@example.com")
	if len(m.entries) != 0 {
		t.Errorf("%d entries left after a success", len(m.entries))
	}
}

func TestForget(t *testing.T) {
	l := New(1, time.Hour)
	l.Record("u")
	l.Forget("u")
	if l.Blocked("u") || len(l.entries) != 0 {
		t.Fatal("failures kept")
	}
	var none *Limiter
	none.Forget("u")
	if r, err := none.Reserve("u"); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
}
