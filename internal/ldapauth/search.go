package ldapauth

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-ldap/ldap/v3"
)

// Directory searches serve compose autocomplete and the CardDAV Directory
// book. They bind as the service account, never with a user's password, and
// follow these rules:
//   - The domain is the caller's, chosen by the caller of Search and never by
//     the query. It is in the filter AND checked again on every entry that
//     comes back, so a server that applies the filter loosely cannot leak
//     another tenant's entries.
//   - The query and the domain are RFC 4515 escaped, and the query is refused
//     (no directory call, no error) when it is too short, too long or holds a
//     control character.
//   - The reply size and the time are bounded; partial results of a size
//     limit are used and are not an outage.
//   - A failure is ErrUnavailable and is reported through the throttled
//     logger: host and fixed step only, never the query, filter, DN or cache
//     key.

const (
	minQueryRunes = 2
	maxQueryBytes = 64
	// galFetchLimit is what one autocomplete search asks for: more than the
	// ten shown, because the caller drops hits.
	galFetchLimit = 20
	// MaxDomainEntries is the most entries one domain listing asks for.
	MaxDomainEntries = 5000
	maxNameRunes     = 256
	maxMailBytes     = 320
)

// ValidQuery reports whether q may be sent to the directory.
func ValidQuery(q string) bool {
	if len(q) > maxQueryBytes || !utf8.ValidString(q) || utf8.RuneCountInString(q) < minQueryRunes {
		return false
	}
	for _, r := range q {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validDomain is a bare host name as a profile address carries it.
func validDomain(domain string) bool {
	if domain == "" || len(domain) > 253 {
		return false
	}
	for _, r := range domain {
		if r <= ' ' || r == 0x7f || r == '@' || r == '*' || r == '(' || r == ')' || r == '\\' {
			return false
		}
	}
	return true
}

// Search finds directory entries whose address is on domain and whose address
// or display name starts with q. It returns at most limit hits (0 means
// galFetchLimit). A refused query gives no hits and no error; a directory that
// cannot answer gives ErrUnavailable.
func (d *Directory) Search(domain, q string, limit int) ([]Hit, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if !validDomain(domain) || !ValidQuery(q) {
		return nil, nil
	}
	if limit <= 0 || limit > galFetchLimit {
		limit = galFetchLimit
	}
	lq := strings.ToLower(q)
	hits, err := d.gal.query.do(d.now, domain+"\x00"+lq, func() ([]Hit, error) {
		esc := ldap.EscapeFilter(lq)
		filter := fmt.Sprintf("(&%s(%s=*@%s)(|(%s=%s*)(%s=%s*)))",
			d.cfg.UserFilter, d.cfg.MailAttribute, ldap.EscapeFilter(domain),
			d.cfg.MailAttribute, esc, d.cfg.DisplayNameAttribute, esc)
		return d.searchHits(domain, filter, galFetchLimit)
	})
	if err != nil {
		return nil, err
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// ListDomain lists directory entries whose address is on domain, up to limit
// (at most MaxDomainEntries). The answer is cached per domain.
func (d *Directory) ListDomain(domain string, limit int) ([]Hit, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if !validDomain(domain) {
		return nil, nil
	}
	if limit <= 0 || limit > MaxDomainEntries {
		limit = MaxDomainEntries
	}
	hits, err := d.gal.domain.do(d.now, domain, func() ([]Hit, error) {
		filter := fmt.Sprintf("(&%s(%s=*@%s))", d.cfg.UserFilter, d.cfg.MailAttribute, ldap.EscapeFilter(domain))
		return d.searchHits(domain, filter, MaxDomainEntries)
	})
	if err != nil {
		return nil, err
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// searchHits runs one search on a fresh connection and returns the entries
// that really are on domain.
func (d *Directory) searchHits(domain, filter string, sizeLimit int) ([]Hit, error) {
	if d.gal.down(d.now()) {
		return nil, ErrUnavailable
	}
	// A full semaphore is "busy", not an outage: no backoff, no log.
	select {
	case d.searchSem <- struct{}{}:
		defer func() { <-d.searchSem }()
	default:
		return nil, ErrUnavailable
	}
	fail := func(step string) {
		d.gal.markDown(d.now())
		if d.gal.allowLog("unavailable", d.now()) {
			d.logger.Warn("ldap: directory search unavailable", "host", d.host, "step", step)
		}
	}
	s, err := d.openWith(fail)
	if err != nil {
		return nil, err
	}
	defer s.close()
	if err := s.serviceBind(); err != nil {
		return nil, err
	}
	res, err := s.conn.Search(ldap.NewSearchRequest(
		d.cfg.UserBase, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		sizeLimit, searchTimeLimit(d.requestTimeout), false, filter,
		[]string{d.cfg.MailAttribute, d.cfg.DisplayNameAttribute}, nil))
	switch {
	case err == nil:
	case ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) && res != nil:
		// The entries that arrived are good. Not an outage.
		if d.gal.allowLog("truncated", d.now()) {
			d.logger.Warn("ldap: directory search truncated", "host", d.host, "limit", sizeLimit)
		}
	case ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject):
		if d.gal.allowLog("base", d.now()) {
			d.logger.Warn("ldap: user base not found", "host", d.host, "step", "search")
		}
		return nil, nil
	default:
		fail("search")
		return nil, ErrUnavailable
	}
	return d.hitsOf(res, domain), nil
}

// searchTimeLimit is the server-side time limit of a directory search, in whole
// seconds: the request timeout rounded up, and at least 1. A sub-second
// timeout must not become 0, which LDAP reads as "no limit".
func searchTimeLimit(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}

// hitsOf turns entries into hits, keeping only an address on domain. An entry
// with several addresses offers the first one on the domain; it is never
// offered under an address of another domain.
func (d *Directory) hitsOf(res *ldap.SearchResult, domain string) []Hit {
	suffix := "@" + domain
	var out []Hit
	seen := map[string]bool{}
	for _, ent := range res.Entries {
		mail := ""
		for _, v := range ent.GetAttributeValues(d.cfg.MailAttribute) {
			v = strings.ToLower(strings.TrimSpace(v))
			if len(v) > maxMailBytes || !strings.HasSuffix(v, suffix) || len(v) == len(suffix) || strings.Count(v, "@") != 1 {
				continue
			}
			if strings.IndexFunc(v, badMailRune) >= 0 {
				continue
			}
			mail = v
			break
		}
		if mail == "" || seen[mail] {
			continue
		}
		seen[mail] = true
		out = append(out, Hit{Mail: mail, DisplayName: CleanText(ent.GetAttributeValue(d.cfg.DisplayNameAttribute))})
	}
	return out
}

func badMailRune(r rune) bool {
	return r <= ' ' || r == 0x7f || r == '<' || r == '>' || r == '"' || r == ',' || r == ';' || r == '(' || r == ')' || r == '\\'
}

// CleanText strips control characters and caps a directory value at 256
// runes: LDAP values may hold newlines or anything else.
func CleanText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxNameRunes {
		s = string([]rune(s)[:maxNameRunes])
	}
	return s
}
