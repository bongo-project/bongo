package ldapd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bongo-project/bongo/internal/domaincache"
)

// Directory is what the server needs of the account directory. The agent
// supplies the same source (and the same hiding rule) as the CardDAV
// Directory book.
type Directory interface {
	// DomainOf is the primary-address domain of the user, read from the
	// stored profile on every call ("" when there is none).
	DomainOf(userID string) (string, error)
	// Entries lists the visible accounts of one domain.
	Entries(domain string) ([]Entry, error)
}

// Entry is one account of the directory.
type Entry struct {
	Address     string
	DisplayName string
}

const (
	cacheTTL        = 60 * time.Second
	maxCacheDomains = 64
	maxNameRunes    = 256
)

// entry is an Entry with its attribute values worked out once, so a search
// compares strings and allocates nothing per entry.
type entry struct {
	address string
	raw     [numAttrs][]string
	lower   [numAttrs][]string
}

var objectClasses = []string{"top", "person", "organizationalPerson", "inetOrgPerson"}

func newEntry(e Entry) entry {
	addr := strings.ToLower(strings.TrimSpace(e.Address))
	name := cleanText(e.DisplayName)
	out := entry{address: addr}

	out.raw[aMail] = []string{addr}
	out.raw[aObjectClass] = objectClasses
	cn := name
	if cn == "" {
		cn = addr
	}
	out.raw[aCN] = []string{cn}
	if name != "" {
		out.raw[aDisplayName] = []string{name}
	}
	// sn is mandatory in inetOrgPerson: the last word of the name, else the
	// whole name, else the local part of the address.
	words := strings.Fields(name)
	sn := addr
	if i := strings.IndexByte(addr, '@'); i > 0 {
		sn = addr[:i]
	}
	switch {
	case len(words) >= 2:
		sn = words[len(words)-1]
		out.raw[aGivenName] = []string{strings.Join(words[:len(words)-1], " ")}
	case len(words) == 1:
		sn = words[0]
	}
	out.raw[aSN] = []string{sn}

	for i := range out.raw {
		for _, v := range out.raw[i] {
			out.lower[i] = append(out.lower[i], strings.ToLower(v))
		}
	}
	return out
}

// cleanText strips control characters and caps the value at maxNameRunes.
func cleanText(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if utf8.RuneCountInString(s) > maxNameRunes {
		s = string([]rune(s)[:maxNameRunes])
	}
	return s
}

type listing struct {
	entries []entry
	fetched time.Time
}

// cache holds each domain's listing for cacheTTL and fills it once however
// many searches arrive together (internal/domaincache, shared with the CardDAV
// Directory book), so a client typing into an autocomplete box never causes a
// scan of the address records or a query of the upstream directory per
// keystroke. A fill is bounded by the request timeout; an error, a panic or a
// timeout is not cached.
type cache struct {
	src Directory
	now func() time.Time
	c   *domaincache.Cache[*listing]
}

func newCache(src Directory, fillTimeout time.Duration) *cache {
	return &cache{src: src, now: time.Now, c: domaincache.New[*listing](cacheTTL, maxCacheDomains, fillTimeout)}
}

// get returns the listing of domain. ctx bounds the wait; the source takes
// no context, so the fill is bounded by the cache's own fill timeout.
func (c *cache) get(ctx context.Context, domain string) (*listing, error) {
	domain = strings.ToLower(domain)
	return c.c.Get(ctx, domain, func(context.Context) (*listing, error) { return c.fill(domain) })
}

func (c *cache) fill(domain string) (*listing, error) {
	raw, err := c.src.Entries(domain)
	if err != nil {
		return nil, fmt.Errorf("listing directory: %w", err)
	}
	suffix := "@" + domain
	l := &listing{fetched: c.now(), entries: make([]entry, 0, len(raw))}
	seen := make(map[string]struct{}, len(raw))
	for _, r := range raw {
		e := newEntry(r)
		// The source is trusted to scope by domain; this is the second line.
		if !strings.HasSuffix(e.address, suffix) || strings.Count(e.address, "@") != 1 || len(e.address) == len(suffix) {
			continue
		}
		if _, dup := seen[e.address]; dup {
			continue
		}
		seen[e.address] = struct{}{}
		l.entries = append(l.entries, e)
	}
	slices.SortFunc(l.entries, func(a, b entry) int { return strings.Compare(a.address, b.address) })
	return l, nil
}
