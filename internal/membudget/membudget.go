// Package membudget bounds the bytes a server holds in memory for its users at
// one time, in total and per user, so that one account's slow or large
// transfers leave room for everyone else's.
package membudget

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Wait is how long Acquire waits for room.
const Wait = 30 * time.Second

// ErrBusy is returned by Acquire when no room came free in time.
var ErrBusy = errors.New("too much message data in memory")

// Budget is a number of bytes shared by all users.
type Budget struct {
	mu               sync.Mutex
	limit, userLimit int64
	used             int64
	users            map[string]int64
	freed            chan struct{} // closed and replaced by every Release
}

// New returns a budget of limit bytes, of which one user holds at most
// userLimit.
func New(limit, userLimit int64) *Budget {
	return &Budget{limit: limit, userLimit: min(userLimit, limit), users: map[string]int64{}, freed: make(chan struct{})}
}

// Limit returns the size of the budget.
func (b *Budget) Limit() int64 { return b.limit }

// Used returns the bytes held now.
func (b *Budget) Used() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// TryAcquire reserves n bytes for the user without waiting, reporting whether
// they fit.
func (b *Budget) TryAcquire(user string, n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.take(user, n)
}

func (b *Budget) take(user string, n int64) bool {
	if n < 0 || b.used+n > b.limit || b.users[user]+n > b.userLimit {
		return false
	}
	b.used += n
	b.users[user] += n
	return true
}

// Release returns n bytes of the user. It panics on more than the user holds,
// so a double release is caught instead of silently widening the budget.
func (b *Budget) Release(user string, n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.users[user] {
		panic("membudget: released more than held")
	}
	b.used -= n
	if b.users[user] -= n; b.users[user] == 0 {
		delete(b.users, user)
	}
	close(b.freed)
	b.freed = make(chan struct{})
}

// Acquire reserves n bytes for the user, waiting up to Wait for room, and
// returns the function that gives them back. A request above the user's limit
// takes the whole limit: it runs, but alone. The caller must hold nothing else
// of the budget, or two of them could wait for each other.
func (b *Budget) Acquire(ctx context.Context, user string, n int64) (release func(), err error) {
	n = min(max(n, 1), b.userLimit)
	ctx, cancel := context.WithTimeout(ctx, Wait)
	defer cancel()
	for {
		b.mu.Lock()
		ok, freed := b.take(user, n), b.freed
		b.mu.Unlock()
		if ok {
			return sync.OnceFunc(func() { b.Release(user, n) }), nil
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ErrBusy
		}
	}
}
