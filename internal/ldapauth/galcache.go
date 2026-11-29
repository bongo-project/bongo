package ldapauth

import (
	"sync"
	"time"
)

// Directory search state (autocomplete and the CardDAV Directory book).
//
// Searches are cached per node and bounded. A cache key is the caller's
// domain plus the query, so one tenant's answer is never served to another. An
// error is never cached; after a failure the directory is skipped for
// searchBackoff so a dead server is not asked on every keystroke. Failures are
// logged at most once per logInterval with the host and a fixed step code.
const (
	// SearchTTL is how long a search answer is trusted: an entry removed or
	// disabled in the directory can show up for up to this long.
	SearchTTL = 10 * time.Minute

	maxSearchConcurrent = 4
	maxGALCacheKeys     = 1024
	maxDomainCacheKeys  = 256
	searchBackoff       = 30 * time.Second
	logInterval         = time.Minute
)

// Hit is one directory entry offered as an address.
type Hit struct {
	// Mail is the lower-case address, on the domain that was searched.
	Mail        string
	DisplayName string
}

type cachedHits struct {
	hits    []Hit
	fetched time.Time
}

type hitFlight struct {
	done chan struct{}
	hits []Hit
	err  error
}

// hitCache is a bounded, time-limited cache with one shared round trip per
// key. max must be set before use.
type hitCache struct {
	max      int
	mu       sync.Mutex
	m        map[string]cachedHits
	inflight map[string]*hitFlight
}

// do returns the cached answer for key while it is younger than SearchTTL,
// else runs fetch once however many callers ask at the same time. Only a
// successful answer is stored.
func (c *hitCache) do(now func() time.Time, key string, fetch func() ([]Hit, error)) ([]Hit, error) {
	c.mu.Lock()
	if c.m == nil {
		c.m = make(map[string]cachedHits)
		c.inflight = make(map[string]*hitFlight)
	}
	if e, ok := c.m[key]; ok && now().Sub(e.fetched) < SearchTTL {
		c.mu.Unlock()
		return e.hits, nil
	}
	if f, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-f.done
		return f.hits, f.err
	}
	f := &hitFlight{done: make(chan struct{})}
	c.inflight[key] = f
	c.mu.Unlock()

	f.hits, f.err = fetch()

	c.mu.Lock()
	delete(c.inflight, key)
	if f.err == nil {
		c.putLocked(key, cachedHits{hits: f.hits, fetched: now()}, now())
	}
	c.mu.Unlock()
	close(f.done)
	return f.hits, f.err
}

// putLocked stores an entry. At the bound, expired entries go first, then
// arbitrary ones.
func (c *hitCache) putLocked(key string, e cachedHits, now time.Time) {
	if _, exists := c.m[key]; !exists && len(c.m) >= c.max {
		for k, v := range c.m {
			if now.Sub(v.fetched) >= SearchTTL {
				delete(c.m, k)
			}
		}
		for k := range c.m {
			if len(c.m) < c.max {
				break
			}
			delete(c.m, k)
		}
	}
	c.m[key] = e
}

func (c *hitCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.m)
}

// galState is the search side of a Directory.
type galState struct {
	query  hitCache // key: domain NUL lower-case query
	domain hitCache // key: domain

	mu        sync.Mutex
	downUntil time.Time
	lastLog   map[string]time.Time
}

func newGalState() galState {
	return galState{
		query:  hitCache{max: maxGALCacheKeys},
		domain: hitCache{max: maxDomainCacheKeys},
	}
}

// down reports whether a recent failure still keeps the directory unasked.
func (g *galState) down(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return now.Before(g.downUntil)
}

func (g *galState) markDown(now time.Time) {
	g.mu.Lock()
	g.downUntil = now.Add(searchBackoff)
	g.mu.Unlock()
}

// allowLog reports whether a message of this kind may be logged now, and
// records it when so: at most once per logInterval per kind.
func (g *galState) allowLog(kind string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastLog == nil {
		g.lastLog = make(map[string]time.Time)
	}
	if last, ok := g.lastLog[kind]; ok && now.Sub(last) < logInterval {
		return false
	}
	g.lastLog[kind] = now
	return true
}
