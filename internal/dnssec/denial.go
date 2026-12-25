package dnssec

import (
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// denial holds the verified NSEC and NSEC3 records of one response: what its
// zone proves not to exist (RFC 4035 section 5.4, RFC 5155 section 8).
type denial struct {
	zone  string
	nsec  []*dns.NSEC
	nsec3 []*dns.NSEC3
	// weak: the zone uses more NSEC3 iterations than are worth computing. It
	// counts as unsigned (RFC 9276 section 3.2).
	weak bool
	ttl  time.Duration
}

// denials returns the NSEC and NSEC3 records of msg that zone signed.
func (l *lookup) denials(msg *dns.Msg, zone string, keys []*dns.DNSKEY) denial {
	den := denial{zone: zone, ttl: maxCacheTTL}
	seen := 0
	for _, rr := range msg.Ns {
		t := rr.Header().Rrtype
		if t != dns.TypeNSEC && t != dns.TypeNSEC3 {
			continue
		}
		if seen++; seen > maxDenialRRs {
			break
		}
		owner := canonical(rr.Header().Name)
		set := rrset(msg.Ns, owner, t)
		if len(set) != 1 || !dns.IsSubDomain(zone, owner) {
			continue
		}
		// No wildcard expansion is accepted for a denial record: the empty
		// denial passed here refuses it.
		ttl, ok := l.verify(msg.Ns, set, zone, keys, denial{})
		if !ok {
			continue
		}
		den.ttl = min(den.ttl, ttl)
		switch r := set[0].(type) {
		case *dns.NSEC:
			den.nsec = append(den.nsec, r)
		case *dns.NSEC3:
			if parentOf(owner) != zone || r.Hash != dns.SHA1 {
				continue
			}
			if r.Iterations > maxIterations {
				den.weak = true
				continue
			}
			den.nsec3 = append(den.nsec3, r)
		}
	}
	return den
}

// absent reports the proof that name has no records of type qtype and is no
// alias: the name exists without them, or it does not exist and no wildcard
// stands in for it.
func (d denial) absent(name string, qtype uint16) bool {
	return d.absentNSEC(name, qtype) || d.absentNSEC3(name, qtype)
}

// unsignedDelegation reports the proof that name is, or is below, a delegation
// without a DS record.
func (d denial) unsignedDelegation(name string) bool {
	if d.weak {
		return true
	}
	for _, n := range d.nsec {
		if canonical(n.Hdr.Name) == name {
			return bareDelegation(n.TypeBitMap)
		}
	}
	if n := d.match3(name); n != nil {
		return bareDelegation(n.TypeBitMap)
	}
	_, next := d.encloser3(name)
	if next == "" {
		return false
	}
	cover := d.cover3(next)
	return cover != nil && cover.Flags&1 != 0 // opt-out: unsigned delegations are left out
}

func bareDelegation(types []uint16) bool {
	return slices.Contains(types, dns.TypeNS) && !slices.Contains(types, dns.TypeDS) && !slices.Contains(types, dns.TypeSOA)
}

// noCloserMatch reports the proof that name does not exist, for a record set
// that a wildcard with this many labels produced.
func (d denial) noCloserMatch(name string, labels int) bool {
	if d.nsecCovering(name) != nil {
		return true
	}
	next := name
	for dns.CountLabel(next) > labels+1 {
		next = parentOf(next)
	}
	return d.cover3(next) != nil
}

// lacks reports that a record's type list, at the name itself, proves that
// there is no qtype. The record of the parent side of a zone cut says nothing
// about the zone below, except about DS; the child side says nothing about DS.
func lacks(types []uint16, qtype uint16) bool {
	if slices.Contains(types, qtype) || slices.Contains(types, dns.TypeCNAME) {
		return false
	}
	soa := slices.Contains(types, dns.TypeSOA)
	if qtype == dns.TypeDS {
		return !soa
	}
	return soa || !slices.Contains(types, dns.TypeNS)
}

// above reports whether a record's type list marks its name as a point below
// which its zone has no say: a delegation or a DNAME.
func above(types []uint16) bool {
	return slices.Contains(types, dns.TypeDNAME) ||
		slices.Contains(types, dns.TypeNS) && !slices.Contains(types, dns.TypeSOA)
}

// NSEC

func (d denial) absentNSEC(name string, qtype uint16) bool {
	for _, n := range d.nsec {
		if canonical(n.Hdr.Name) == name {
			return lacks(n.TypeBitMap, qtype)
		}
	}
	n := d.nsecCovering(name)
	if n == nil {
		return false
	}
	next := canonical(n.NextDomain)
	if dns.IsSubDomain(name, next) {
		return true // name exists, only as a parent of other names
	}
	// The closest existing ancestor is the longer of the names name shares with
	// the two ends of the gap.
	owner := canonical(n.Hdr.Name)
	labels := max(dns.CompareDomainName(name, owner), dns.CompareDomainName(name, next))
	encloser := name
	for dns.CountLabel(encloser) > labels {
		encloser = parentOf(encloser)
	}
	if !dns.IsSubDomain(d.zone, encloser) {
		return false
	}
	wildcard := wildcardOf(encloser)
	for _, w := range d.nsec {
		if canonical(w.Hdr.Name) == wildcard {
			return lacks(w.TypeBitMap, qtype)
		}
	}
	return d.nsecCovering(wildcard) != nil
}

// nsecCovering returns the record whose gap contains name.
func (d denial) nsecCovering(name string) *dns.NSEC {
	for _, n := range d.nsec {
		owner, next := canonical(n.Hdr.Name), canonical(n.NextDomain)
		if !dns.IsSubDomain(d.zone, name) || !dns.IsSubDomain(d.zone, next) {
			continue
		}
		if compareNames(owner, name) >= 0 || dns.IsSubDomain(owner, name) && above(n.TypeBitMap) {
			continue
		}
		// The last record of a zone points back to its apex.
		if compareNames(name, next) < 0 || next == d.zone {
			return n
		}
	}
	return nil
}

func wildcardOf(encloser string) string {
	if encloser == "." {
		return "*."
	}
	return "*." + encloser
}

// compareNames orders names as RFC 4034 section 6.1 does: label by label from
// the right, by the octets of the lower-case label.
func compareNames(a, b string) int {
	la, lb := wireLabels(a), wireLabels(b)
	for i := 1; i <= len(la) && i <= len(lb); i++ {
		if c := strings.Compare(la[len(la)-i], lb[len(lb)-i]); c != 0 {
			return c
		}
	}
	return len(la) - len(lb)
}

// wireLabels returns the labels of a canonical name with escapes resolved.
func wireLabels(name string) []string {
	buf := make([]byte, 256)
	n, err := dns.PackDomainName(name, buf, 0, nil, false)
	if err != nil {
		return nil
	}
	var out []string
	for i := 0; i < n && buf[i] != 0; i += int(buf[i]) + 1 {
		out = append(out, string(buf[i+1:i+1+int(buf[i])]))
	}
	return out
}

// NSEC3

func (d denial) match3(name string) *dns.NSEC3 {
	for _, n := range d.nsec3 {
		if dns.IsSubDomain(d.zone, name) && n.Match(name) {
			return n
		}
	}
	return nil
}

func (d denial) cover3(name string) *dns.NSEC3 {
	for _, n := range d.nsec3 {
		if dns.IsSubDomain(d.zone, name) && !n.Match(name) && n.Cover(name) {
			return n
		}
	}
	return nil
}

// encloser3 returns the closest existing ancestor of name and the name one
// label longer, or two empty strings without a proof of the ancestor.
func (d denial) encloser3(name string) (encloser, next string) {
	next = name
	for ce := parentOf(name); ce != "" && dns.IsSubDomain(d.zone, ce); ce = parentOf(ce) {
		if n := d.match3(ce); n != nil {
			if above(n.TypeBitMap) {
				return "", ""
			}
			return ce, next
		}
		next = ce
	}
	return "", ""
}

func (d denial) absentNSEC3(name string, qtype uint16) bool {
	if n := d.match3(name); n != nil {
		return lacks(n.TypeBitMap, qtype)
	}
	encloser, next := d.encloser3(name)
	if encloser == "" || d.cover3(next) == nil {
		return false
	}
	wildcard := wildcardOf(encloser)
	if n := d.match3(wildcard); n != nil {
		return lacks(n.TypeBitMap, qtype)
	}
	return d.cover3(wildcard) != nil
}
