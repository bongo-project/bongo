package handlers

import (
	"context"
	"errors"
	"sync"
	"time"
)

// A published feed needs no login, and building one reads every event of its
// owner. So a built feed is kept for a short time, few are built at once, and
// one feed has a largest size. Whether the calendar is still published, and
// the token and password, are checked on every request before the cache.

const (
	// feedTTL is how long a change to a published calendar may take to show.
	// Subscribers are told to ask again after publishMaxAge anyway.
	feedTTL = time.Minute
	// maxFeedCost bounds what one feed is built from, in davlimit.Cost units.
	maxFeedCost = 64 << 20
	// maxFeedCacheBytes bounds the feeds kept, over all users.
	maxFeedCacheBytes = 64 << 20
	// maxFeedBuilds is how many are built at once, and feedBuildWait how long
	// a request waits for its turn.
	maxFeedBuilds = 2
	feedBuildWait = 20 * time.Second
)

var (
	errFeedBusy     = errors.New("too many feeds are being built")
	errFeedTooLarge = errors.New("the calendar is too large to publish")
)

type feedKey struct {
	owner, calendar string
	busy            bool
}

type builtFeed struct {
	body  []byte
	etag  string
	built time.Time
}

type feedCache struct {
	ttl    time.Duration
	builds chan struct{}

	mu    sync.Mutex
	feeds map[feedKey]*builtFeed
	bytes int
}

func newFeedCache(ttl time.Duration) *feedCache {
	return &feedCache{ttl: ttl, builds: make(chan struct{}, maxFeedBuilds), feeds: map[feedKey]*builtFeed{}}
}

// get returns the kept feed of key, or builds and keeps it. The body is shared
// and must not be changed.
func (c *feedCache) get(ctx context.Context, key feedKey, build func(context.Context) (*builtFeed, error)) (*builtFeed, error) {
	if f := c.fresh(key); f != nil {
		return f, nil
	}
	timer := time.NewTimer(feedBuildWait)
	defer timer.Stop()
	select {
	case c.builds <- struct{}{}:
	case <-timer.C:
		return nil, errFeedBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.builds }()
	// Another request may have built it while this one waited.
	if f := c.fresh(key); f != nil {
		return f, nil
	}
	started := time.Now()
	f, err := build(ctx)
	if err != nil {
		return nil, err
	}
	f.built = started
	c.keep(key, f)
	return f, nil
}

func (c *feedCache) fresh(key feedKey) *builtFeed {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.feeds[key]; f != nil && time.Since(f.built) < c.ttl {
		return f
	}
	return nil
}

// keep stores f and drops what is out of date, then the oldest feeds while the
// cache is over its size.
func (c *feedCache) keep(key feedKey, f *builtFeed) {
	if len(f.body) > maxFeedCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop(key)
	for k, old := range c.feeds {
		if time.Since(old.built) >= c.ttl {
			c.drop(k)
		}
	}
	for c.bytes+len(f.body) > maxFeedCacheBytes {
		var oldest feedKey
		var at time.Time
		for k, old := range c.feeds {
			if at.IsZero() || old.built.Before(at) {
				oldest, at = k, old.built
			}
		}
		c.drop(oldest)
	}
	c.feeds[key] = f
	c.bytes += len(f.body)
}

func (c *feedCache) drop(key feedKey) {
	if f := c.feeds[key]; f != nil {
		c.bytes -= len(f.body)
		delete(c.feeds, key)
	}
}
