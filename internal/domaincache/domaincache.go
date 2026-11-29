// Package domaincache is the per-domain directory cache shared by the CardDAV
// Directory book and the LDAP directory listener: one value per key for a TTL,
// a bounded number of keys, and a single fill per key however many callers
// arrive together.
//
// The fill runs in its own goroutine with a context bounded by the fill
// timeout, so neither a panic nor a hang in the source can wedge a key:
//
//   - A panic is recovered and reported to every waiter as ErrFillPanic.
//   - When the fill timeout passes, the flight is finished with ErrTimeout and
//     the key released, so the next caller starts a fresh fill. A source that
//     ignores its context keeps its goroutine until it returns, and its late
//     result is discarded; at most one such goroutine per key per fill timeout.
//   - Every caller waits on the flight or its own context, whichever ends
//     first.
//
// An error is never cached.
package domaincache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// ErrTimeout is returned when the fill did not finish within the fill
	// timeout.
	ErrTimeout = errors.New("domaincache: fill timed out")
	// ErrFillPanic is returned when the fill panicked.
	ErrFillPanic = errors.New("domaincache: fill panicked")
)

// Cache holds one value per key. The zero value is not usable; use New.
type Cache[V any] struct {
	ttl         time.Duration
	maxKeys     int
	fillTimeout time.Duration

	mu       sync.Mutex
	now      func() time.Time
	m        map[string]item[V]
	inflight map[string]*flight[V]
}

type item[V any] struct {
	v  V
	at time.Time
}

type flight[V any] struct {
	done chan struct{}
	v    V
	err  error
}

// finish records the outcome and wakes the waiters. Called under the cache
// mutex by settle, once per flight.
func (f *flight[V]) finish(v V, err error) {
	f.v, f.err = v, err
	close(f.done)
}

// New returns a cache holding at most maxKeys values for ttl each, whose
// fills are bounded by fillTimeout.
func New[V any](ttl time.Duration, maxKeys int, fillTimeout time.Duration) *Cache[V] {
	return &Cache[V]{
		ttl:         ttl,
		maxKeys:     maxKeys,
		fillTimeout: fillTimeout,
		now:         time.Now,
		m:           make(map[string]item[V]),
		inflight:    make(map[string]*flight[V]),
	}
}

// SetClock replaces the clock used for the TTL (tests).
func (c *Cache[V]) SetClock(now func() time.Time) {
	c.mu.Lock()
	c.now = now
	c.mu.Unlock()
}

// Len is the number of cached keys.
func (c *Cache[V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// Get returns the cached value of key, or fills it. Concurrent callers for one
// key share a single fill. A caller whose ctx ends first gets ctx's error;
// the fill carries on for the others.
func (c *Cache[V]) Get(ctx context.Context, key string, fill func(context.Context) (V, error)) (V, error) {
	c.mu.Lock()
	if it, ok := c.m[key]; ok && c.now().Sub(it.at) < c.ttl {
		c.mu.Unlock()
		return it.v, nil
	}
	f, ok := c.inflight[key]
	if !ok {
		f = &flight[V]{done: make(chan struct{})}
		c.inflight[key] = f
		go c.run(key, f, fill)
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.v, f.err
	case <-ctx.Done():
		var zero V
		return zero, fmt.Errorf("domaincache: waiting for %q: %w", key, ctx.Err())
	}
}

func (c *Cache[V]) run(key string, f *flight[V], fill func(context.Context) (V, error)) {
	ctx, cancel := context.WithTimeout(context.Background(), c.fillTimeout)
	defer cancel()
	// The watchdog finishes the flight at the deadline even when fill ignores
	// ctx. Deferred after cancel, so stop runs first and a fill that returned
	// in time does not trip it.
	stop := context.AfterFunc(ctx, func() {
		var zero V
		c.settle(key, f, zero, ErrTimeout, false)
	})
	defer stop()

	var (
		v   V
		err error
	)
	defer func() {
		if r := recover(); r != nil {
			var zero V
			v, err = zero, fmt.Errorf("%w (%T)", ErrFillPanic, r)
		}
		c.settle(key, f, v, err, err == nil)
	}()
	v, err = fill(ctx)
}

// settle finishes f and releases its key, storing v when store is set. Under
// c.mu, f is in inflight exactly while it is unfinished, so the first of the
// fill and the watchdog wins and the other does nothing: a late result is
// discarded. The value is stored before the waiters wake, so a waiter that
// calls Get again finds it.
func (c *Cache[V]) settle(key string, f *flight[V], v V, err error, store bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[key] != f {
		return
	}
	delete(c.inflight, key)
	if store {
		c.putLocked(key, v)
	}
	f.finish(v, err)
}

func (c *Cache[V]) putLocked(key string, v V) {
	now := c.now()
	if _, ok := c.m[key]; !ok && len(c.m) >= c.maxKeys {
		for k, it := range c.m {
			if now.Sub(it.at) >= c.ttl {
				delete(c.m, k)
			}
		}
		for k := range c.m {
			if len(c.m) < c.maxKeys {
				break
			}
			delete(c.m, k)
		}
	}
	c.m[key] = item[V]{v: v, at: now}
}
