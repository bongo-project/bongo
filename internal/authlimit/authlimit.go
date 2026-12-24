// Package authlimit provides a small per-key sliding-window counter used to
// throttle repeated authentication failures (brute-force defence). It is shared
// by the protocol front-ends (IMAP, CalDAV/CardDAV) that authenticate a client
// and want to lock out a source after too many failures.
package authlimit

import (
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/bongo-project/bongo/internal/netx"
)

// ErrBlocked is returned by Reserve for a key over its failure budget.
var ErrBlocked = errors.New("too many failed attempts")

// ErrBusy is returned by Reserve when the attempts already running for the key
// did not finish in time. It says nothing about the credential and is not a
// failure.
var ErrBusy = errors.New("too many attempts at once, try again")

// reserveWait is how long Reserve waits for running attempts of the same key.
const reserveWait = 5 * time.Second

// sweepEvery bounds map growth: every N recorded failures the whole map is
// swept for entries whose window has elapsed, keeping memory O(active failing
// keys) without a background timer.
const sweepEvery = 1024

// maxEntries bounds the keys held at once, whatever the number of source
// addresses and account names a client sends.
const maxEntries = 100_000

type state struct {
	count int
	first time.Time // first failure in the current window
	// running counts the reserved attempts. An entry is never removed while it
	// is above zero.
	running int
	// wake is closed when a running attempt ends; nil when nobody waits.
	wake chan struct{}
}

// Limiter is a concurrency-safe per-key failed-attempt counter. Construct it
// with New; the zero value is not usable. A nil *Limiter is treated as
// disabled (all methods are no-ops / report not-blocked), which keeps callers
// that never configured one simple.
//
// A key that is an IP address counts under its client network: the IPv4
// address, or the /64 for IPv6 (netx.ClientKey). An IPv6 address counts under
// its /48 as well, with netx.SiteAllowance times the budget.
type Limiter struct {
	mu      sync.Mutex
	wait    time.Duration
	max     int
	window  time.Duration
	entries map[string]*state
	sweep   int
	nowFn   func() time.Time // nil = time.Now (injectable for tests)
}

// New returns a Limiter that blocks a key once it accumulates maxFailures
// failures within window. window also bounds how long a blocked key stays
// locked out and how long an idle key's count is remembered.
func New(maxFailures int, window time.Duration) *Limiter {
	return &Limiter{
		max:     maxFailures,
		window:  window,
		wait:    reserveWait,
		entries: make(map[string]*state),
	}
}

func (l *Limiter) now() time.Time {
	if l.nowFn != nil {
		return l.nowFn()
	}
	return time.Now()
}

// budget is one map key and the failures it may hold.
type budget struct {
	key string
	max int
}

// budgets returns what key counts under.
func (l *Limiter) budgets(key string) []budget {
	b := []budget{{netx.ClientKey(key), l.max}}
	if site := netx.SiteKey(key); site != "" {
		b = append(b, budget{site, l.max * netx.SiteAllowance})
	}
	return b
}

// live returns the entry of k with an elapsed window cleared, or nil when there
// is none. The caller holds mu.
func (l *Limiter) live(k string) *state {
	st := l.entries[k]
	if st == nil || st.count == 0 || l.now().Sub(st.first) <= l.window {
		return st
	}
	st.count = 0
	return l.tidy(k, st)
}

// tidy removes an entry that holds nothing any more and returns what is left
// of it. The caller holds mu.
func (l *Limiter) tidy(k string, st *state) *state {
	if st.count > 0 || st.running > 0 {
		return st
	}
	delete(l.entries, k)
	return nil
}

// Blocked reports whether key has exceeded its failure budget within the active
// window. It is a reading only: to check a credential, use Reserve, which also
// counts the attempts that are still running.
func (l *Limiter) Blocked(key string) bool {
	if l == nil || key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.blocked(l.budgets(key))
}

func (l *Limiter) blocked(bs []budget) bool {
	for _, b := range bs {
		if st := l.live(b.key); st != nil && st.count >= b.max {
			return true
		}
	}
	return false
}

// Reserve admits one attempt for every key before its credential is checked, so
// that parallel attempts cannot all pass while none has failed yet: failures
// plus running attempts never exceed the budget. When only running attempts
// fill it, Reserve waits for them, because a mail client opens several
// connections at once and all of them have the right password. It returns
// ErrBlocked when the failures alone fill the budget, and ErrBusy when the wait
// is over.
//
// The caller records the outcome with Fail, Record or Succeed and then calls
// release, once or more often. release alone records nothing.
func (l *Limiter) Reserve(keys ...string) (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	var bs []budget
	for _, k := range keys {
		if k != "" {
			bs = append(bs, l.budgets(k)...)
		}
	}
	var timeout <-chan time.Time
	for {
		wake, err := l.tryReserve(bs)
		if err != nil {
			return nil, err
		}
		if wake == nil {
			return sync.OnceFunc(func() { l.release(bs) }), nil
		}
		if timeout == nil {
			t := time.NewTimer(l.wait)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-wake:
		case <-timeout:
			return nil, ErrBusy
		}
	}
}

// tryReserve takes a place under every budget, or returns the channel to wait
// on before trying again.
func (l *Limiter) tryReserve(bs []budget) (<-chan struct{}, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocked(bs) {
		return nil, ErrBlocked
	}
	for _, b := range bs {
		if st := l.entries[b.key]; st != nil && st.running > 0 && st.count+st.running >= b.max {
			if st.wake == nil {
				st.wake = make(chan struct{})
			}
			return st.wake, nil
		}
	}
	for _, b := range bs {
		l.entry(b.key).running++
	}
	return nil, nil
}

func (l *Limiter) release(bs []budget) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range bs {
		st := l.entries[b.key]
		st.running--
		if st.wake != nil {
			close(st.wake)
			st.wake = nil
		}
		l.tidy(b.key, st)
	}
}

// entry returns the live entry of k, making it when there is none. The caller
// holds mu.
func (l *Limiter) entry(k string) *state {
	if st := l.live(k); st != nil {
		return st
	}
	if len(l.entries) >= maxEntries {
		l.makeRoom()
	}
	st := &state{}
	l.entries[k] = st
	return st
}

// Record registers a failed attempt for key and reports whether key is now
// blocked. A fresh window is started when the previous one has elapsed.
func (l *Limiter) Record(key string) bool {
	if l == nil || key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.sweep++
	if l.sweep >= sweepEvery {
		l.dropExpired()
	}
	over := false
	for _, b := range l.budgets(key) {
		st := l.entry(b.key)
		if st.count == 0 {
			st.first = l.now()
		}
		st.count++
		over = over || st.count >= b.max
	}
	return over
}

// Forget drops the failures recorded for key.
func (l *Limiter) Forget(key string) {
	if l == nil || key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range l.budgets(key) {
		l.forgive(b.key, maxEntries)
	}
}

// forgive takes up to n failures off k. The caller holds mu.
func (l *Limiter) forgive(k string, n int) {
	if st := l.live(k); st != nil {
		st.count = max(st.count-n, 0)
		l.tidy(k, st)
	}
}

// dropExpired removes the entries whose window has elapsed. The caller holds mu.
func (l *Limiter) dropExpired() {
	l.sweep = 0
	for k := range l.entries {
		l.live(k)
	}
}

// makeRoom brings a full map down to nine tenths, so its cost is spread over
// the next maxEntries/10 new keys. Expired entries go first, then keys that are
// not blocked, and blocked ones only when nothing else is left. The caller
// holds mu.
func (l *Limiter) makeRoom() {
	l.dropExpired()
	const target = maxEntries / 10 * 9
	for _, blockedToo := range []bool{false, true} {
		for k, st := range l.entries {
			if len(l.entries) <= target {
				return
			}
			if st.running == 0 && (blockedToo || st.count < l.max) {
				delete(l.entries, k)
			}
		}
	}
}

// pairKey builds the per-(IP, account) key. The prefix and NUL separators keep
// it from colliding with a plain IP key. The account is lowercased and trimmed
// only; aliases are deliberately not resolved, as that would need a lookup that
// reveals whether an account exists. Legacy accounts differing only by case
// share a pair; that edge is accepted. A pair keeps its own window, so a live
// pair started late in an earlier IP window can be forgiven into a new one,
// allowing at most one burst of about twice the limit. The account is whatever
// the client typed, so the key holds its hash: a fixed size.
func pairKey(ip, account string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(account))))
	return "acct\x00" + netx.ClientKey(ip) + "\x00" + string(sum[:])
}

// Fail records a failed attempt against both the source IP and the
// (IP, account) pair, and reports whether the IP is now blocked. An empty ip
// records nothing.
func (l *Limiter) Fail(ip, account string) bool {
	if l == nil || ip == "" {
		return false
	}
	l.Record(pairKey(ip, account))
	return l.Record(ip)
}

// Succeed registers a successful authentication of account from ip. It
// forgives only the failures previously recorded for that same normalised
// (IP, account) pair, by subtracting them from the IP counter. A success never
// clears the IP counter outright: otherwise an attacker could log in to their
// own account between guesses and get unlimited guesses against others.
func (l *Limiter) Succeed(ip, account string) {
	if l == nil || ip == "" {
		return
	}
	pk := pairKey(ip, account)

	l.mu.Lock()
	defer l.mu.Unlock()

	pair := l.live(pk)
	if pair == nil {
		return
	}
	n := pair.count
	l.forgive(pk, n)
	for _, b := range l.budgets(ip) {
		l.forgive(b.key, n)
	}
}
