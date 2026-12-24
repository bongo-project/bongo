// Package dnssec implements an in-process DNSSEC validating resolver, used to
// authenticate DANE TLSA records for outbound SMTP (RFC 4033-4035, 5155, 6698,
// 7672).
//
// A lookup has three outcomes, and callers must keep them apart:
//
//   - secure: the answer, or the proof that there is none, has an unbroken
//     signature chain from the IANA root trust anchor.
//   - insecure: a signed parent zone proves that the name is in an unsigned
//     zone. DANE does not apply there.
//   - an error: neither could be shown (a failed query, missing or bad
//     signatures). An attacker who removes signatures ends up here, so an error
//     must never be read as "insecure".
//
// The chain is walked from the root down to the zone that signed the answer.
// Names in a response never decide which zone is asked next, so a response
// cannot make the walk loop.
package dnssec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// Limits of one Lookup and of the cache.
const (
	lookupTimeout  = 30 * time.Second // the whole lookup, every query included
	queryTimeout   = 5 * time.Second  // one query; it is tried twice
	maxQueries     = 40               // queries sent for one lookup
	maxVerify      = 100              // signatures checked for one lookup
	maxAliases     = 8                // CNAME and DNAME steps followed
	maxDenialRRs   = 16               // NSEC and NSEC3 records looked at in one response
	maxIterations  = 100              // NSEC3 iterations; above it a zone counts as unsigned (RFC 9276)
	maxCacheTTL    = time.Hour        // a cached zone is validated again after this at the latest
	maxCacheZones  = 4096             // names the cache holds
	maxNameLabels  = 30               // a longer name is not looked up
	zoneKeyRevoked = 0x80             // DNSKEY REVOKE flag (RFC 5011)
)

// ErrUnverified is wrapped by every error that means the DNS data could not be
// shown to be either secure or insecure.
var ErrUnverified = errors.New("dnssec: answer not verified")

// Root trust anchors (IANA DS records for the root KSK, digest type 2 / SHA-256).
// Published at https://data.iana.org/root-anchors/root-anchors.xml.
var rootAnchors = []anchor{
	{keyTag: 20326, algorithm: 8, digestType: 2, digest: "E06D44B80B8F1D39A95C0B0D7C65D08458E880409BBC683457104237C7F8EC8D"}, // KSK-2017
	{keyTag: 38696, algorithm: 8, digestType: 2, digest: "683D2D0ACB8C9B712A1948B27F741219298D0A450D612C483AF444A4C0FB2B16"}, // KSK-2024
}

type anchor struct {
	keyTag     uint16
	algorithm  uint8
	digestType uint8
	digest     string
}

// Validator is a DNSSEC-validating stub resolver. It is safe for concurrent use.
type Validator struct {
	// query fetches a DNS message for (name, qtype). It is injectable for tests;
	// the default queries the configured recursive resolver with DO+CD set.
	query func(ctx context.Context, name string, qtype uint16) (*dns.Msg, error)

	mu    sync.Mutex
	zones map[string]zoneState // validated steps of the walk, by name
	now   func() time.Time
}

// zoneState is what a parent zone proved about a name: it is a signed zone with
// these keys, it is an unsigned zone, or (both unset) it is not a zone of its own.
type zoneState struct {
	keys     []*dns.DNSKEY
	insecure bool
	expires  time.Time
}

// New creates a Validator that resolves via the given recursive resolver
// (host:port, e.g. "1.1.1.1:53"). The resolver need not validate DNSSEC itself:
// records are fetched with CD=1 and validated here.
func New(resolver string) *Validator {
	c := &dns.Client{Timeout: queryTimeout}
	v := &Validator{zones: make(map[string]zoneState), now: time.Now}
	v.query = func(ctx context.Context, name string, qtype uint16) (*dns.Msg, error) {
		msg, err := exchangeDO(ctx, c, resolver, name, qtype)
		if err != nil && ctx.Err() == nil {
			msg, err = exchangeDO(ctx, c, resolver, name, qtype)
		}
		return msg, err
	}
	return v
}

// Lookup resolves name/qtype, following aliases. secure reports that the
// result is authenticated: the records returned, or that there are none.
// secure false without an error means that the name is proven to be in an
// unsigned zone; no records are returned then, because nothing vouches for
// them. Every other outcome is an error.
func (v *Validator) Lookup(ctx context.Context, name string, qtype uint16) (rrs []dns.RR, secure bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	l := &lookup{v: v, ctx: ctx, queries: maxQueries, verifies: maxVerify}
	name = canonical(name)
	for range maxAliases {
		if dns.CountLabel(name) > maxNameLabels {
			return nil, false, fmt.Errorf("%w: name too long", ErrUnverified)
		}
		rrs, alias, insecure, err := l.step(name, qtype)
		if err != nil {
			return nil, false, err
		}
		if insecure {
			return nil, false, nil
		}
		if alias == "" {
			return rrs, true, nil
		}
		name = alias
	}
	return nil, false, fmt.Errorf("%w: too many aliases", ErrUnverified)
}

// lookup is the state of one Lookup: what it may still spend.
type lookup struct {
	v        *Validator
	ctx      context.Context
	queries  int
	verifies int
}

func (l *lookup) ask(name string, qtype uint16) (*dns.Msg, error) {
	if l.queries <= 0 {
		return nil, fmt.Errorf("%w: too many queries", ErrUnverified)
	}
	l.queries--
	msg, err := l.v.query(l.ctx, name, qtype)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnverified, err)
	}
	if msg.Rcode != dns.RcodeSuccess && msg.Rcode != dns.RcodeNameError {
		return nil, fmt.Errorf("%w: %s for %s %s", ErrUnverified, dns.RcodeToString[msg.Rcode], name, dns.TypeToString[qtype])
	}
	return msg, nil
}

// step resolves one name: its records, the name it is an alias of, the proof
// that it has no such records (all empty), or that it is in an unsigned zone.
func (l *lookup) step(name string, qtype uint16) (rrs []dns.RR, alias string, insecure bool, err error) {
	msg, askErr := l.ask(name, qtype)
	if askErr == nil {
		signer := signerOf(msg, name)
		if signer != "" {
			keys, unsigned, err := l.zoneKeys(signer, true)
			if err == nil && unsigned {
				return nil, "", true, nil
			}
			if err == nil {
				rrs, alias, ok := l.read(msg, name, qtype, signer, keys)
				if ok {
					return rrs, alias, false, nil
				}
			}
		}
	}
	// Nothing verified. That is fine only where a parent proves that the name
	// is in an unsigned zone, whose servers may not answer such queries at all.
	_, unsigned, err := l.zoneKeys(name, false)
	switch {
	case err != nil:
		return nil, "", false, err
	case unsigned:
		return nil, "", true, nil
	case askErr != nil:
		return nil, "", false, askErr
	}
	return nil, "", false, fmt.Errorf("%w: no valid signature for %s %s", ErrUnverified, name, dns.TypeToString[qtype])
}

// read takes what msg proves about name, with the keys of the signing zone.
func (l *lookup) read(msg *dns.Msg, name string, qtype uint16, zone string, keys []*dns.DNSKEY) (rrs []dns.RR, alias string, ok bool) {
	den := l.denials(msg, zone, keys)
	if set := rrset(msg.Answer, name, qtype); len(set) > 0 {
		_, ok := l.verify(msg.Answer, set, zone, keys, den)
		return set, "", ok
	}
	if set := rrset(msg.Answer, name, dns.TypeCNAME); len(set) == 1 {
		if _, ok := l.verify(msg.Answer, set, zone, keys, den); ok {
			return nil, canonical(set[0].(*dns.CNAME).Target), true
		}
	}
	for owner := parentOf(name); owner != "" && dns.IsSubDomain(zone, owner); owner = parentOf(owner) {
		set := rrset(msg.Answer, owner, dns.TypeDNAME)
		if len(set) != 1 {
			continue
		}
		if _, ok := l.verify(msg.Answer, set, zone, keys, den); !ok {
			return nil, "", false
		}
		target := canonical(set[0].(*dns.DNAME).Target)
		return nil, canonical(strings.TrimSuffix(name, owner) + strings.TrimPrefix(target, ".")), true
	}
	return nil, "", den.absent(name, qtype)
}

// zoneKeys walks from the root to name. It returns the keys of the zone name is
// in, or insecure when a signed zone on the way proves that the next one is
// unsigned. With apex set, name must be a zone itself.
func (l *lookup) zoneKeys(name string, apex bool) (keys []*dns.DNSKEY, insecure bool, err error) {
	zone := "."
	st, err := l.zone(zone, "", nil)
	if err != nil {
		return nil, false, err
	}
	keys = st.keys
	labels := dns.SplitDomainName(name)
	for i := len(labels) - 1; i >= 0; i-- {
		child := canonical(strings.Join(labels[i:], "."))
		st, err := l.zone(child, zone, keys)
		if err != nil {
			return nil, false, err
		}
		if st.insecure {
			return nil, true, nil
		}
		if st.keys != nil {
			zone, keys = child, st.keys
		}
	}
	if apex && zone != name {
		return nil, false, fmt.Errorf("%w: %s signs records but is not a zone", ErrUnverified, name)
	}
	return keys, false, nil
}

// zone returns what the enclosing zone parent proves about name. Failures are
// not cached, and what is cached ends with the signatures it rests on.
func (l *lookup) zone(name, parent string, parentKeys []*dns.DNSKEY) (zoneState, error) {
	v := l.v
	v.mu.Lock()
	st, ok := v.zones[name]
	v.mu.Unlock()
	if ok && v.now().Before(st.expires) {
		return st, nil
	}

	st, ttl, err := l.fetchZone(name, parent, parentKeys)
	if err != nil {
		return zoneState{}, err
	}
	if ttl <= 0 {
		return st, nil
	}
	st.expires = v.now().Add(min(ttl, maxCacheTTL))
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.zones) >= maxCacheZones {
		v.evict()
	}
	v.zones[name] = st
	return st, nil
}

// evict makes room: expired names go, or a quarter of all when none has.
func (v *Validator) evict() {
	now := v.now()
	for k, st := range v.zones {
		if !now.Before(st.expires) {
			delete(v.zones, k)
		}
	}
	for k := range v.zones {
		if len(v.zones) <= maxCacheZones*3/4 {
			return
		}
		delete(v.zones, k)
	}
}

func (l *lookup) fetchZone(name, parent string, parentKeys []*dns.DNSKEY) (zoneState, time.Duration, error) {
	var ds []dns.RR
	ttl := maxCacheTTL
	if name != "." {
		msg, err := l.ask(name, dns.TypeDS)
		if err != nil {
			return zoneState{}, 0, err
		}
		den := l.denials(msg, parent, parentKeys)
		if ds = rrset(msg.Answer, name, dns.TypeDS); len(ds) == 0 {
			if den.unsignedDelegation(name) {
				return zoneState{insecure: true}, den.ttl, nil
			}
			// Not a zone of its own, or no proof at all. Reading the second as the
			// first is safe: the data below must then be signed by the parent.
			if den.absent(name, dns.TypeDS) {
				return zoneState{}, den.ttl, nil
			}
			return zoneState{}, 0, nil
		}
		dsTTL, ok := l.verify(msg.Answer, ds, parent, parentKeys, den)
		if !ok {
			return zoneState{}, 0, fmt.Errorf("%w: DS set of %s", ErrUnverified, name)
		}
		ttl = dsTTL
		if ds = usableDS(ds); len(ds) == 0 {
			return zoneState{insecure: true}, ttl, nil // RFC 4035 section 5.2
		}
	}

	msg, err := l.ask(name, dns.TypeDNSKEY)
	if err != nil {
		return zoneState{}, 0, err
	}
	set := rrset(msg.Answer, name, dns.TypeDNSKEY)
	var keys []*dns.DNSKEY
	for _, rr := range set {
		if k := rr.(*dns.DNSKEY); k.Flags&dns.ZONE != 0 && k.Flags&zoneKeyRevoked == 0 && k.Protocol == 3 {
			keys = append(keys, k)
		}
	}
	trusted := matchDS(keys, ds)
	if name == "." {
		trusted = matchAnchors(keys, rootAnchors)
	}
	// The DNSKEY set must be signed by a key the parent (or the anchor) names.
	keyTTL, ok := l.verify(msg.Answer, set, name, trusted, denial{})
	if !ok {
		return zoneState{}, 0, fmt.Errorf("%w: DNSKEY set of %s", ErrUnverified, name)
	}
	return zoneState{keys: keys}, min(ttl, keyTTL), nil
}

// verify checks that one signature in section over set is current and made by
// one of zone's keys. It returns how long the set may be used. A set expanded
// from a wildcard needs the proof that the name itself does not exist.
func (l *lookup) verify(section, set []dns.RR, zone string, keys []*dns.DNSKEY, den denial) (time.Duration, bool) {
	if len(set) == 0 {
		return 0, false
	}
	h := set[0].Header()
	now := l.v.now()
	for _, sig := range rrsigsFor(section, canonical(h.Name), h.Rrtype) {
		if canonical(sig.SignerName) != zone || !sig.ValidityPeriod(now) {
			continue
		}
		for _, k := range keys {
			if k.KeyTag() != sig.KeyTag || k.Algorithm != sig.Algorithm {
				continue
			}
			if l.verifies <= 0 {
				return 0, false
			}
			l.verifies--
			if sig.Verify(k, set) != nil {
				continue
			}
			if int(sig.Labels) < ownerLabels(h.Name) && !den.noCloserMatch(canonical(h.Name), int(sig.Labels)) {
				continue
			}
			ttl := time.Duration(min(h.Ttl, sig.OrigTtl)) * time.Second
			return min(ttl, untilExpiry(sig, now)), true
		}
	}
	return 0, false
}

// untilExpiry is the time left before sig expires. Expiration is a 32-bit serial
// number (RFC 4034 section 3.1.5), so the difference is taken modulo 2^32.
func untilExpiry(sig *dns.RRSIG, now time.Time) time.Duration {
	d := (int64(sig.Expiration) - now.Unix()) & (1<<32 - 1)
	if d >= 1<<31 {
		d -= 1 << 32
	}
	return time.Duration(d) * time.Second
}

// signerOf returns the zone that claims to have signed what msg says about name:
// the signer of a record at or above name, or else of a denial. Only name or an
// ancestor of it can be the signer.
func signerOf(msg *dns.Msg, name string) string {
	for _, section := range [][]dns.RR{msg.Answer, msg.Ns} {
		for _, rr := range section {
			sig, ok := rr.(*dns.RRSIG)
			if !ok {
				continue
			}
			signer := canonical(sig.SignerName)
			if !dns.IsSubDomain(signer, name) {
				continue
			}
			denies := sig.TypeCovered == dns.TypeNSEC || sig.TypeCovered == dns.TypeNSEC3
			if denies || dns.IsSubDomain(canonical(sig.Hdr.Name), name) {
				return signer
			}
		}
	}
	return ""
}

// usableDS drops the DS records with a digest or key algorithm this package
// cannot check, and SHA-1 digests when there is a better one (RFC 4509).
func usableDS(set []dns.RR) []dns.RR {
	var strong, sha1 []dns.RR
	for _, rr := range set {
		d := rr.(*dns.DS)
		switch d.Algorithm {
		case dns.RSASHA1, dns.RSASHA1NSEC3SHA1, dns.RSASHA256, dns.RSASHA512, dns.ECDSAP256SHA256, dns.ECDSAP384SHA384, dns.ED25519:
		default:
			continue
		}
		switch d.DigestType {
		case dns.SHA256, dns.SHA384:
			strong = append(strong, rr)
		case dns.SHA1:
			sha1 = append(sha1, rr)
		}
	}
	if len(strong) > 0 {
		return strong
	}
	return sha1
}

// matchAnchors returns the DNSKEYs that match an embedded root trust anchor.
func matchAnchors(keys []*dns.DNSKEY, anchors []anchor) []*dns.DNSKEY {
	var out []*dns.DNSKEY
	for _, k := range keys {
		for _, a := range anchors {
			if k.KeyTag() != a.keyTag || k.Algorithm != a.algorithm {
				continue
			}
			ds := k.ToDS(a.digestType)
			if ds != nil && strings.EqualFold(ds.Digest, a.digest) {
				out = append(out, k)
			}
		}
	}
	return out
}

// matchDS returns the DNSKEYs whose digest matches a DS record.
func matchDS(keys []*dns.DNSKEY, dsSet []dns.RR) []*dns.DNSKEY {
	var out []*dns.DNSKEY
	for _, k := range keys {
		for _, rr := range dsSet {
			d := rr.(*dns.DS)
			if k.KeyTag() != d.KeyTag || k.Algorithm != d.Algorithm {
				continue
			}
			computed := k.ToDS(d.DigestType)
			if computed != nil && strings.EqualFold(computed.Digest, d.Digest) {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

func canonical(name string) string { return dns.CanonicalName(name) }

// parentOf returns name without its first label, "" for the root.
func parentOf(name string) string {
	if name == "." {
		return ""
	}
	i, end := dns.NextLabel(name, 0)
	if end {
		return "."
	}
	return name[i:]
}

// ownerLabels counts the labels of an owner name the way the RRSIG Labels field
// does: without the root and without a leading wildcard.
func ownerLabels(name string) int {
	n := dns.CountLabel(name)
	if strings.HasPrefix(name, "*.") {
		n--
	}
	return n
}

// rrset returns the records of one name and type.
func rrset(rrs []dns.RR, name string, rrtype uint16) []dns.RR {
	var out []dns.RR
	for _, rr := range rrs {
		h := rr.Header()
		if h.Rrtype == rrtype && h.Class == dns.ClassINET && canonical(h.Name) == name {
			// One spelling of the name: the library compares case-sensitively.
			c := dns.Copy(rr)
			c.Header().Name = name
			out = append(out, c)
		}
	}
	return out
}

func rrsigsFor(rrs []dns.RR, name string, covered uint16) []*dns.RRSIG {
	var out []*dns.RRSIG
	for _, rr := range rrs {
		if s, ok := rr.(*dns.RRSIG); ok && s.TypeCovered == covered && canonical(s.Hdr.Name) == name {
			out = append(out, s)
		}
	}
	return out
}

// exchangeDO performs a DNS query with EDNS0 DO (DNSSEC records) and CD
// (Checking Disabled — deliver records for local validation) set, with TCP
// fallback on truncation.
func exchangeDO(ctx context.Context, c *dns.Client, resolver, name string, qtype uint16) (*dns.Msg, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	m.SetEdns0(4096, true)
	m.CheckingDisabled = true

	resp, _, err := c.ExchangeContext(ctx, m, resolver)
	if err != nil {
		return nil, fmt.Errorf("dnssec: query %s/%d: %w", name, qtype, err)
	}
	if resp.Truncated {
		tc := *c
		tc.Net = "tcp"
		resp, _, err = tc.ExchangeContext(ctx, m, resolver)
		if err != nil {
			return nil, fmt.Errorf("dnssec: tcp query %s/%d: %w", name, qtype, err)
		}
	}
	return resp, nil
}
