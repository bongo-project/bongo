package smtp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bongo-project/bongo/internal/netx"
)

// MTA-STS policy modes (RFC 8461 §3.2).
const (
	MTASTSModeEnforce = "enforce"
	MTASTSModeTesting = "testing"
	MTASTSModeNone    = "none"
)

const (
	// mtaSTSMaxPolicyBytes bounds the fetched policy body.
	mtaSTSMaxPolicyBytes = 64 * 1024
	// mtaSTSRefresh is how long a policy is used before it is fetched again,
	// even when its id has not changed.
	mtaSTSRefresh = 7 * 24 * time.Hour
	// mtaSTSMaxAge caps the published max_age (RFC 8461 section 3.2): how long a
	// policy stays in force when it cannot be fetched again.
	mtaSTSMaxAge = 31557600 * time.Second
	// mtaSTSRetryFetch is how long a failed fetch is remembered.
	mtaSTSRetryFetch = 5 * time.Minute
	// mtaSTSMaxDomains bounds the cache.
	mtaSTSMaxDomains = 10000
)

// MTASTSPolicy is a parsed MTA-STS policy for a recipient domain.
type MTASTSPolicy struct {
	Mode   string   // enforce | testing | none
	MX     []string // MX host patterns (may use a leading "*." wildcard)
	MaxAge int      // seconds
}

// MXMatches reports whether an MX hostname is authorised by the policy's mx
// patterns. A "*." wildcard matches exactly one leftmost label (RFC 8461 §4.1).
func (p *MTASTSPolicy) MXMatches(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, pat := range p.MX {
		pat = strings.ToLower(strings.TrimSuffix(pat, "."))
		if pat == host {
			return true
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:] // ".example.com"
			if strings.HasSuffix(host, suffix) {
				label := host[:len(host)-len(suffix)]
				if label != "" && !strings.Contains(label, ".") {
					return true
				}
			}
		}
	}
	return false
}

// mtaSTSEntry is what is known about one domain. policy is nil when only a
// failed fetch is remembered.
type mtaSTSEntry struct {
	policy  *MTASTSPolicy
	id      string
	refresh time.Time // fetch again from then on
	expires time.Time // do not use the policy any more

	failedID   string // the last fetch failed for this id
	failedErr  error
	retryFetch time.Time
}

// MTASTSCache discovers, fetches, and caches MTA-STS policies per recipient
// domain. It is safe for concurrent use. The DNS TXT lookup and HTTPS policy
// fetch are injectable for testing.
type MTASTSCache struct {
	mu        sync.Mutex
	entries   map[string]mtaSTSEntry
	lookupTXT func(ctx context.Context, name string) ([]string, error)
	fetch     func(ctx context.Context, url string) (string, error)
	now       func() time.Time
}

// NewMTASTSCache creates a cache backed by the system resolver and a
// WebPKI-validating HTTPS client.
// allowPrivate lets policy hosts be on private addresses.
func NewMTASTSCache(allowPrivate bool) *MTASTSCache {
	client := netx.NewMTASTSClient(allowPrivate)
	return &MTASTSCache{
		entries: make(map[string]mtaSTSEntry),
		lookupTXT: func(ctx context.Context, name string) ([]string, error) {
			return net.DefaultResolver.LookupTXT(ctx, name)
		},
		fetch: func(ctx context.Context, url string) (string, error) {
			return fetchMTASTSPolicy(ctx, client, url)
		},
		now: time.Now,
	}
}

// PolicyFor returns the recipient domain's active MTA-STS policy, or nil if the
// domain publishes none. A policy that was fetched before stays in force until
// its max_age ends, whatever DNS says: when the _mta-sts record cannot be found
// or a newer policy cannot be fetched, the cached one is used (RFC 8461 section
// 3.3). Without a cached policy, a domain that advertises MTA-STS but whose
// policy cannot be fetched or parsed returns an error so the caller can decide
// how strict to be.
func (c *MTASTSCache) PolicyFor(ctx context.Context, domain string) (*MTASTSPolicy, error) {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	id := c.stsRecordID(ctx, domain)

	c.mu.Lock()
	ent := c.entries[domain]
	now := c.now()
	c.mu.Unlock()
	if !now.Before(ent.expires) {
		ent.policy, ent.id = nil, ""
	}
	if id == "" || ent.policy != nil && ent.id == id && now.Before(ent.refresh) {
		return ent.policy, nil
	}
	if ent.failedID == id && now.Before(ent.retryFetch) {
		return ent.fallback()
	}

	policy, err := c.fetchPolicy(ctx, domain)
	if err != nil {
		if ctx.Err() != nil {
			return ent.policy, err // our own deadline says nothing about the domain
		}
		ent.failedID, ent.failedErr, ent.retryFetch = id, err, now.Add(mtaSTSRetryFetch)
		c.put(domain, ent)
		return ent.fallback()
	}
	age := time.Duration(min(policy.MaxAge, int(mtaSTSMaxAge/time.Second))) * time.Second
	if age <= 0 {
		age = time.Hour
	}
	c.put(domain, mtaSTSEntry{policy: policy, id: id, refresh: now.Add(min(age, mtaSTSRefresh)), expires: now.Add(age)})
	return policy, nil
}

// fallback is the answer after a failed fetch: the policy still in force, or
// else the error.
func (e mtaSTSEntry) fallback() (*MTASTSPolicy, error) {
	if e.policy != nil {
		return e.policy, nil
	}
	return nil, e.failedErr
}

func (c *MTASTSCache) fetchPolicy(ctx context.Context, domain string) (*MTASTSPolicy, error) {
	body, err := c.fetch(ctx, "https://mta-sts."+domain+"/.well-known/mta-sts.txt")
	if err != nil {
		return nil, fmt.Errorf("mta-sts: fetch policy for %s: %w", domain, err)
	}
	policy, err := parseMTASTSPolicy(body)
	if err != nil {
		return nil, fmt.Errorf("mta-sts: parse policy for %s: %w", domain, err)
	}
	return policy, nil
}

// put stores ent. A full cache first loses the domains without a policy in
// force, then any quarter of the rest.
func (c *MTASTSCache) put(domain string, ent mtaSTSEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, known := c.entries[domain]; !known && len(c.entries) >= mtaSTSMaxDomains {
		now := c.now()
		for d, e := range c.entries {
			if e.policy == nil || !now.Before(e.expires) {
				delete(c.entries, d)
			}
		}
		for d := range c.entries {
			if len(c.entries) <= mtaSTSMaxDomains*3/4 {
				break
			}
			delete(c.entries, d)
		}
	}
	c.entries[domain] = ent
}

// stsRecordID returns the id= value from the _mta-sts TXT record, or "" if the
// domain publishes no valid MTA-STS record. The id changes when the policy is
// updated, which invalidates the cache.
func (c *MTASTSCache) stsRecordID(ctx context.Context, domain string) string {
	txts, err := c.lookupTXT(ctx, "_mta-sts."+domain)
	if err != nil {
		return ""
	}
	for _, txt := range txts {
		if !strings.Contains(txt, "v=STSv1") {
			continue
		}
		for _, part := range strings.Split(txt, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(part, "id=") {
				return strings.TrimSpace(part[3:])
			}
		}
	}
	return ""
}

// parseMTASTSPolicy parses an mta-sts.txt policy body (RFC 8461 §3.2).
func parseMTASTSPolicy(body string) (*MTASTSPolicy, error) {
	p := &MTASTSPolicy{}
	var sawVersion bool
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(strings.ToLower(key))
		val = strings.TrimSpace(val)
		switch key {
		case "version":
			if strings.EqualFold(val, "STSv1") {
				sawVersion = true
			}
		case "mode":
			p.Mode = strings.ToLower(val)
		case "mx":
			if val != "" {
				p.MX = append(p.MX, val)
			}
		case "max_age":
			if n, err := strconv.Atoi(val); err == nil {
				p.MaxAge = n
			}
		}
	}
	if !sawVersion {
		return nil, fmt.Errorf("missing STSv1 version")
	}
	switch p.Mode {
	case MTASTSModeEnforce, MTASTSModeTesting, MTASTSModeNone:
	default:
		return nil, fmt.Errorf("invalid mode %q", p.Mode)
	}
	return p, nil
}

// fetchMTASTSPolicy fetches the policy over HTTPS with WebPKI validation.
// Per RFC 8461 §3.3 redirects are not followed and the body is size-bounded.
func fetchMTASTSPolicy(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("policy fetch status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, mtaSTSMaxPolicyBytes))
	if err != nil {
		return "", err
	}
	return string(body), nil
}
