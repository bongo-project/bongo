package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"hash"
	"sync"
	"time"
)

// DAV clients send HTTP Basic credentials with every request, so without a
// cache each PROPFIND or REPORT costs a bcrypt comparison. verifiedCache
// remembers, for a short time, that an exact credential matched an exact
// stored hash; it skips only that comparison. Everything else on the protocol
// path (login lookup, profile read, standing, feature switch, app password
// record read, directory liveness, enforcement of app passwords) still runs on
// every request. See "DAV verified-credential cache" in docs/design/auth.md.
const (
	// verifiedCacheTTL is measured from the bcrypt comparison that succeeded;
	// a hit does not extend it.
	verifiedCacheTTL = 5 * time.Minute
	// verifiedCacheMax bounds the entries held per process.
	verifiedCacheMax = 4096
	// bcryptMaxPassword is the length beyond which bcrypt ignores bytes. A
	// longer secret is never cached: one valid credential with varying
	// ignored suffixes would otherwise fill the cache.
	bcryptMaxPassword = 72
)

// Credential kinds in the cache key.
const (
	credAccount     = "account"
	credAppPassword = "app"
)

type verifiedEntry struct {
	// hashDigest is SHA-256 of the stored hash the credential verified
	// against. A hit needs the current stored hash to match it, so a password
	// change or an app password rewrite invalidates the entry.
	hashDigest [sha256.Size]byte
	expires    time.Time
	added      time.Time
}

// verifiedCache is node-local memory only: nothing in it reaches Pebble,
// Raft, a backup or a log. Keys are HMAC-SHA256 under a per-process random
// key, so neither the password nor anything reversible is held.
type verifiedCache struct {
	mu      sync.Mutex
	hmacKey [32]byte
	entries map[[sha256.Size]byte]verifiedEntry
	now     func() time.Time
	ttl     time.Duration
	max     int
}

func newVerifiedCache() *verifiedCache {
	c := &verifiedCache{
		entries: make(map[[sha256.Size]byte]verifiedEntry),
		now:     time.Now,
		ttl:     verifiedCacheTTL,
		max:     verifiedCacheMax,
	}
	// crypto/rand.Read never returns an error (Go 1.24+): it aborts the
	// process if the system source fails.
	_, _ = rand.Read(c.hmacKey[:])
	return c
}

// key binds the entry to one user, one credential (the account password, or
// one app password by its lookup id) and the presented secret. Every field is
// length-prefixed so no two different tuples share an encoding.
func (c *verifiedCache) key(userID, kind, credID, secret string) [sha256.Size]byte {
	m := hmac.New(sha256.New, c.hmacKey[:])
	for _, f := range []string{userID, kind, credID, secret} {
		writeField(m, f)
	}
	var k [sha256.Size]byte
	m.Sum(k[:0])
	return k
}

func writeField(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	h.Write([]byte(s))
}

// hit reports whether k verified against exactly storedHash within the TTL.
// A stale or mismatched entry is dropped.
func (c *verifiedCache) hit(k [sha256.Size]byte, storedHash []byte) bool {
	digest := sha256.Sum256(storedHash)
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok {
		return false
	}
	if !c.now().Before(e.expires) || subtle.ConstantTimeCompare(e.hashDigest[:], digest[:]) != 1 {
		delete(c.entries, k)
		return false
	}
	return true
}

// add records a successful comparison of k against storedHash. Only call it
// after bcrypt accepted the credential: failures are never cached.
//
// Every insert first drops all expired entries, so no entry outlives its TTL
// by more than the time to the next insert. The scan is bounded by max and
// only runs on a miss that already paid for a bcrypt comparison, which costs
// far more. If the cache is still full, the oldest entry goes.
func (c *verifiedCache) add(k [sha256.Size]byte, storedHash []byte) {
	now := c.now()
	e := verifiedEntry{hashDigest: sha256.Sum256(storedHash), expires: now.Add(c.ttl), added: now}
	c.mu.Lock()
	defer c.mu.Unlock()
	var oldest [sha256.Size]byte
	var oldestAt time.Time
	first := true
	for ek, ev := range c.entries {
		if !now.Before(ev.expires) {
			delete(c.entries, ek)
			continue
		}
		if first || ev.added.Before(oldestAt) {
			oldest, oldestAt, first = ek, ev.added, false
		}
	}
	if _, exists := c.entries[k]; !exists && len(c.entries) >= c.max {
		delete(c.entries, oldest)
	}
	c.entries[k] = e
}

func (c *verifiedCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// compareVerified is compareHash with the cache in front: a hit skips the
// comparison, a successful comparison is recorded, a failure is not. A nil
// cache, or a secret longer than bcrypt reads, always compares.
func compareVerified(c *verifiedCache, userID, kind, credID string, storedHash []byte, secret string) error {
	if c == nil || len(secret) > bcryptMaxPassword {
		return compareHash(storedHash, []byte(secret))
	}
	k := c.key(userID, kind, credID, secret)
	if c.hit(k, storedHash) {
		return nil
	}
	if err := compareHash(storedHash, []byte(secret)); err != nil {
		return err
	}
	c.add(k, storedHash)
	return nil
}
