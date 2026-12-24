package dnssec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// world is a small DNS: it answers like honest servers behind a resolver do,
// with the signatures and the proofs of absence a signed zone gives.
type world struct {
	t       *testing.T
	zones   map[string]*wzone
	v       *Validator
	now     time.Time
	queries []string
	tamper  func(name string, qtype uint16, m *dns.Msg) *dns.Msg // the attacker
}

type wzone struct {
	*zone
	signed bool
	nsec3  bool
	optOut bool
	rrs    []dns.RR
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, zones: map[string]*wzone{}, now: fixedTime}
	root := newZone(t, ".")
	w.zones["."] = &wzone{zone: root, signed: true}
	w.v = mockChain(t, root, nil)
	w.v.now = func() time.Time { return w.now }
	w.v.query = func(ctx context.Context, name string, qtype uint16) (*dns.Msg, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		w.queries = append(w.queries, name+"/"+dns.TypeToString[qtype])
		m := w.answer(name, qtype)
		if w.tamper != nil {
			m = w.tamper(name, qtype, m)
		}
		if m == nil {
			return nil, errors.New("timeout")
		}
		return m, nil
	}
	return w
}

func rr(t *testing.T, s string) dns.RR {
	t.Helper()
	r, err := dns.NewRR(s)
	if err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return r
}

// add creates a zone below its parent and its records.
func (w *world) add(name string, signed bool, rrs ...string) *wzone {
	w.t.Helper()
	z := &wzone{zone: newZone(w.t, name), signed: signed}
	parent := w.zoneOf(parentOf(z.name))
	parent.rrs = append(parent.rrs, rr(w.t, z.name+" 3600 IN NS ns."+z.name))
	if signed {
		ds := z.key.ToDS(dns.SHA256)
		ds.Hdr.Ttl = 3600
		parent.rrs = append(parent.rrs, ds)
	}
	z.rrs = append(z.rrs, rr(w.t, z.name+" 3600 IN SOA ns. host. 1 1 1 1 1"), rr(w.t, z.name+" 3600 IN NS ns."+z.name), z.key)
	for _, s := range rrs {
		z.rrs = append(z.rrs, rr(w.t, s))
	}
	w.zones[z.name] = z
	return z
}

func (w *world) zoneOf(name string) *wzone {
	for ; name != ""; name = parentOf(name) {
		if z := w.zones[name]; z != nil {
			return z
		}
	}
	return w.zones["."]
}

func (z *wzone) types(name string) (types []uint16) {
	for _, r := range z.rrs {
		if t := r.Header().Rrtype; canonical(r.Header().Name) == name && !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	if name == "." {
		types = append(types, dns.TypeSOA, dns.TypeNS, dns.TypeDNSKEY)
	}
	slices.Sort(types)
	return types
}

func (z *wzone) set(name string, qtype uint16) []dns.RR {
	if name == "." && qtype == dns.TypeDNSKEY {
		return []dns.RR{z.key}
	}
	return rrset(z.rrs, name, qtype)
}

// signedSet returns set, with its signature when the zone is signed. labels
// other than zero makes the signature one of a wildcard.
func (z *wzone) signedSet(set []dns.RR) []dns.RR {
	if !z.signed {
		return set
	}
	return append(slices.Clone(set), z.sign(set))
}

func (w *world) answer(name string, qtype uint16) *dns.Msg {
	m := new(dns.Msg)
	z := w.zoneOf(name)
	if qtype == dns.TypeDS && name != "." {
		z = w.zoneOf(parentOf(name))
	}
	if set := z.set(name, qtype); len(set) > 0 {
		m.Answer = z.signedSet(set)
		return m
	}
	if set := z.set(name, dns.TypeCNAME); len(set) > 0 {
		m.Answer = z.signedSet(set)
		return m
	}
	for up := parentOf(name); up != "" && dns.IsSubDomain(z.name, up); up = parentOf(up) {
		if set := z.set(up, dns.TypeDNAME); len(set) > 0 {
			m.Answer = z.signedSet(set)
			return m
		}
		if len(z.types(name)) > 0 {
			continue
		}
		if set := z.set("*."+up, qtype); len(set) > 0 {
			// Signed as the wildcard, delivered under the name asked for.
			sig := z.sign(set)
			for _, r := range set {
				r.Header().Name = name
			}
			sig.Hdr.Name = name
			m.Answer = append(set, sig)
			m.Ns = z.denial(name)
			return m
		}
	}
	if z.signed {
		m.Ns = z.denial(name)
	}
	return m
}

// names returns every name of the zone in order, with its empty parents.
func (z *wzone) names() []string {
	var out []string
	add := func(n string) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	add(z.name)
	for _, r := range z.rrs {
		n := canonical(r.Header().Name)
		if z.optOut && slices.Contains(z.types(n), dns.TypeNS) && !slices.Contains(z.types(n), dns.TypeDS) && n != z.name {
			continue
		}
		for ; n != "" && dns.IsSubDomain(z.name, n); n = parentOf(n) {
			if z.nsec3 || len(z.types(n)) > 0 {
				add(n)
			}
		}
	}
	slices.SortFunc(out, compareNames)
	return out
}

// denial returns the signed NSEC or NSEC3 records that say something about
// name, one of its parents or a wildcard there, or the whole chain for "".
func (z *wzone) denial(name string) []dns.RR {
	names := z.names()
	var about []string
	for n := name; n != "" && dns.IsSubDomain(z.name, n); n = parentOf(n) {
		about = append(about, n, wildcardOf(n))
	}
	wanted := func(d denial) bool {
		return name == "" || slices.ContainsFunc(about, func(n string) bool {
			return d.match3(n) != nil || d.cover3(n) != nil || d.nsecCovering(n) != nil || len(d.nsec) > 0 && d.nsec[0].Hdr.Name == n
		})
	}
	var out []dns.RR
	if !z.nsec3 {
		for i, n := range names {
			r := &dns.NSEC{Hdr: dns.RR_Header{Name: n, Rrtype: dns.TypeNSEC, Class: dns.ClassINET, Ttl: 300},
				NextDomain: names[(i+1)%len(names)], TypeBitMap: z.types(n)}
			if wanted(denial{zone: z.name, nsec: []*dns.NSEC{r}}) {
				out = append(out, r, z.sign([]dns.RR{r}))
			}
		}
		return out
	}
	hash := map[string]string{}
	for _, n := range names {
		hash[dns.HashName(n, dns.SHA1, 1, "ab")] = n
	}
	var hashes []string
	for h := range hash {
		hashes = append(hashes, h)
	}
	slices.Sort(hashes)
	for i, h := range hashes {
		r := &dns.NSEC3{Hdr: dns.RR_Header{Name: strings.ToLower(h) + "." + strings.TrimPrefix(z.name, "."), Rrtype: dns.TypeNSEC3, Class: dns.ClassINET, Ttl: 300},
			Hash: dns.SHA1, Iterations: 1, SaltLength: 1, Salt: "ab", HashLength: 20,
			NextDomain: hashes[(i+1)%len(hashes)], TypeBitMap: z.types(hash[h])}
		if z.optOut {
			r.Flags = 1
		}
		if wanted(denial{zone: z.name, nsec3: []*dns.NSEC3{r}}) {
			out = append(out, r, z.sign([]dns.RR{r}))
		}
	}
	return out
}

type outcome string

const (
	isSecure   outcome = "secure"
	isInsecure outcome = "insecure"
	isError    outcome = "error"
)

func (w *world) lookup(name string, qtype uint16) (int, outcome) {
	w.t.Helper()
	rrs, secure, err := w.v.Lookup(w.t.Context(), name, qtype)
	switch {
	case err != nil:
		if !errors.Is(err, ErrUnverified) {
			w.t.Errorf("error %v does not wrap ErrUnverified", err)
		}
		if secure || rrs != nil {
			w.t.Error("an error came with records or as secure")
		}
		return 0, isError
	case secure:
		return len(rrs), isSecure
	case rrs != nil:
		w.t.Error("records of an unsigned zone returned")
	}
	return 0, isInsecure
}

func (w *world) want(name string, qtype uint16, n int, want outcome) {
	w.t.Helper()
	if gotN, got := w.lookup(name, qtype); got != want || gotN != n {
		w.t.Errorf("%s %s: %d records, %s; want %d, %s", name, dns.TypeToString[qtype], gotN, got, n, want)
	}
}

const tlsa1 = " 3600 IN TLSA 3 1 1 abcdef0123456789"

func standardWorld(t *testing.T, nsec3 bool) *world {
	w := newWorld(t)
	w.zones["."].nsec3 = nsec3
	w.add("test.", true).nsec3 = nsec3
	z := w.add("good.test.", true,
		"good.test. 3600 IN MX 10 mx.good.test.",
		"mx.good.test. 3600 IN A 192.0.2.1",
		"_25._tcp.mx.good.test."+tlsa1,
		"_25._tcp.alias.good.test. 3600 IN CNAME _25._tcp.mx.good.test.",
		"_25._tcp.far.good.test. 3600 IN CNAME tlsa.other.test.",
		"_25._tcp.lost.good.test. 3600 IN CNAME x.plain.test.",
		"_tcp.dn.good.test. 3600 IN DNAME _tcp.mx.good.test.",
		"*.wild.good.test."+tlsa1,
		"none.good.test. 3600 IN A 192.0.2.2",
	)
	z.nsec3 = nsec3
	w.add("other.test.", true, "tlsa.other.test."+tlsa1).nsec3 = nsec3
	w.add("plain.test.", false, "plain.test. 3600 IN MX 10 mx.plain.test.", "_25._tcp.mx.plain.test."+tlsa1)
	return w
}

func TestLookupOutcomes(t *testing.T) {
	for _, nsec3 := range []bool{false, true} {
		t.Run(fmt.Sprintf("nsec3=%v", nsec3), func(t *testing.T) {
			w := standardWorld(t, nsec3)
			for _, tc := range []struct {
				name  string
				qtype uint16
				n     int
				want  outcome
			}{
				{"good.test.", dns.TypeMX, 1, isSecure},
				{"GOOD.test", dns.TypeMX, 1, isSecure},
				{"_25._tcp.mx.good.test.", dns.TypeTLSA, 1, isSecure},
				{"_25._tcp.alias.good.test.", dns.TypeTLSA, 1, isSecure},
				{"_25._tcp.far.good.test.", dns.TypeTLSA, 1, isSecure},
				{"_25._tcp.dn.good.test.", dns.TypeTLSA, 1, isSecure},
				{"_25.wild.good.test.", dns.TypeTLSA, 1, isSecure},
				{"_25._tcp.none.good.test.", dns.TypeTLSA, 0, isSecure}, // proven absent
				{"mx.good.test.", dns.TypeTLSA, 0, isSecure},
				{"_tcp.mx.good.test.", dns.TypeTLSA, 0, isSecure}, // exists only as a parent
				{"nowhere.test.", dns.TypeMX, 0, isSecure},
				{"plain.test.", dns.TypeMX, 0, isInsecure},
				{"_25._tcp.mx.plain.test.", dns.TypeTLSA, 0, isInsecure},
				{"_25._tcp.lost.good.test.", dns.TypeTLSA, 0, isInsecure},
			} {
				w.want(tc.name, tc.qtype, tc.n, tc.want)
			}
		})
	}
}

// An unsigned zone whose servers fail on these queries is still unsigned.
func TestUnsignedZoneWithBrokenServers(t *testing.T) {
	w := standardWorld(t, false)
	w.tamper = func(name string, _ uint16, m *dns.Msg) *dns.Msg {
		if strings.HasSuffix(name, ".plain.test.") {
			return nil
		}
		return m
	}
	w.want("_25._tcp.mx.plain.test.", dns.TypeTLSA, 0, isInsecure)
}

func TestOptOutDelegationIsInsecure(t *testing.T) {
	w := newWorld(t)
	tld := w.add("test.", true)
	tld.nsec3, tld.optOut = true, true
	w.add("plain.test.", false, "plain.test. 3600 IN MX 10 mx.plain.test.")
	w.add("good.test.", true, "good.test. 3600 IN MX 10 mx.good.test.")
	w.want("plain.test.", dns.TypeMX, 0, isInsecure)
	w.want("good.test.", dns.TypeMX, 1, isSecure)
}

func stripSigs(m *dns.Msg) *dns.Msg {
	keep := func(in []dns.RR) (out []dns.RR) {
		for _, r := range in {
			if t := r.Header().Rrtype; t != dns.TypeRRSIG && t != dns.TypeNSEC && t != dns.TypeNSEC3 {
				out = append(out, r)
			}
		}
		return out
	}
	m.Answer, m.Ns = keep(m.Answer), keep(m.Ns)
	return m
}

// Whatever somebody on the DNS path changes, a signed domain never looks
// secure with their data and never looks unsigned.
func TestAttacksEndInAnError(t *testing.T) {
	const tlsaName = "_25._tcp.mx.good.test."
	only := func(names string, f func(w *world, m *dns.Msg) *dns.Msg) func(*world) {
		return func(w *world) {
			w.tamper = func(name string, qtype uint16, m *dns.Msg) *dns.Msg {
				if slices.Contains(strings.Fields(names), name+"/"+dns.TypeToString[qtype]) {
					return f(w, m)
				}
				return m
			}
		}
	}
	empty := func(*world, *dns.Msg) *dns.Msg { return new(dns.Msg) }
	attacks := map[string]func(*world){
		"timeout":      only(tlsaName+"/TLSA", func(*world, *dns.Msg) *dns.Msg { return nil }),
		"empty answer": only(tlsaName+"/TLSA", empty),
		"records removed, own denial kept": only(tlsaName+"/TLSA", func(w *world, _ *dns.Msg) *dns.Msg {
			return &dns.Msg{Ns: w.zones["good.test."].denial(tlsaName)}
		}),
		"DS timeout":     only("good.test./DS", func(*world, *dns.Msg) *dns.Msg { return nil }),
		"DS removed":     only("good.test./DS", empty),
		"DNSKEY removed": only("good.test./DNSKEY", empty),
		"servfail": only(tlsaName+"/TLSA", func(_ *world, m *dns.Msg) *dns.Msg {
			m.Rcode = dns.RcodeServerFailure
			return m
		}),
		"signatures removed": func(w *world) {
			w.tamper = func(_ string, _ uint16, m *dns.Msg) *dns.Msg { return stripSigs(m) }
		},
		"answer of another signed zone": only(tlsaName+"/TLSA", func(w *world, _ *dns.Msg) *dns.Msg {
			return w.answer("tlsa.other.test.", dns.TypeTLSA)
		}),
		"other zone's records under this name": only(tlsaName+"/TLSA", func(w *world, _ *dns.Msg) *dns.Msg {
			set := []dns.RR{rr(w.t, tlsaName+tlsa1)}
			return &dns.Msg{Answer: append(set, w.zones["other.test."].sign(set))}
		}),
		"denial of another zone": only(tlsaName+"/TLSA", func(w *world, _ *dns.Msg) *dns.Msg {
			return &dns.Msg{Ns: w.zones["other.test."].denial("")}
		}),
		"denial of the parent zone": only(tlsaName+"/TLSA", func(w *world, _ *dns.Msg) *dns.Msg {
			return &dns.Msg{Ns: w.zones["test."].denial("")}
		}),
		"another zone's missing DS": only("good.test./DS", func(w *world, _ *dns.Msg) *dns.Msg {
			for i, r := range w.zones["test."].denial("") {
				if r.Header().Name == "plain.test." {
					return &dns.Msg{Ns: w.zones["test."].denial("")[i : i+2]}
				}
			}
			return new(dns.Msg)
		}),
		"wildcard answer for a name that exists": only("mx.wild.good.test./TLSA "+tlsaName+"/TLSA", func(w *world, _ *dns.Msg) *dns.Msg {
			m := w.answer("x.wild.good.test.", dns.TypeTLSA)
			m.Ns = nil
			return m
		}),
	}
	for name, attack := range attacks {
		for _, nsec3 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s nsec3=%v", name, nsec3), func(t *testing.T) {
				w := standardWorld(t, nsec3)
				attack(w)
				w.want(tlsaName, dns.TypeTLSA, 0, isError)
				// Nothing of it is remembered.
				w.tamper = nil
				w.want(tlsaName, dns.TypeTLSA, 1, isSecure)
			})
		}
	}
}

// A wildcard set replayed for a name that has records of its own lacks the
// proof that the name does not exist.
func TestWildcardNeedsProofOfAbsence(t *testing.T) {
	w := standardWorld(t, false)
	w.tamper = func(name string, qtype uint16, m *dns.Msg) *dns.Msg {
		if qtype == dns.TypeTLSA {
			m.Ns = nil
		}
		return m
	}
	w.want("_25.wild.good.test.", dns.TypeTLSA, 0, isError)
}

// Signer names in a response do not decide where the validator goes next.
func TestHostileSignerNamesAreNotFollowed(t *testing.T) {
	w := standardWorld(t, false)
	w.tamper = func(name string, qtype uint16, m *dns.Msg) *dns.Msg {
		if !strings.HasSuffix(name, "good.test.") {
			return m
		}
		var out []dns.RR
		for i := range 200 {
			for _, r := range m.Answer {
				c := dns.Copy(r)
				if sig, ok := c.(*dns.RRSIG); ok {
					sig.SignerName = []string{fmt.Sprintf("z%d.evil.test.", i), name, "good.test."}[i%3]
					sig.Signature = "AAAA" + sig.Signature[4:]
				}
				out = append(out, c)
			}
		}
		m.Answer = out
		return m
	}
	w.want("_25._tcp.mx.good.test.", dns.TypeTLSA, 0, isError)
	if len(w.queries) > maxQueries {
		t.Errorf("%d queries", len(w.queries))
	}
	for _, q := range w.queries {
		if strings.Contains(q, "evil") {
			t.Errorf("asked for %s, a name taken from a response", q)
		}
	}
}

func TestLookupLimits(t *testing.T) {
	w := newWorld(t)
	w.add("test.", true, "a.test. 3600 IN CNAME b.test.", "b.test. 3600 IN CNAME a.test.")
	w.want("a.test.", dns.TypeMX, 0, isError)
	w.want(strings.Repeat("a.", maxNameLabels)+"test.", dns.TypeMX, 0, isError)

	l := &lookup{v: w.v, ctx: t.Context(), queries: 1, verifies: 0}
	set := w.zones["."].signedSet([]dns.RR{w.zones["."].key})
	if _, ok := l.verify(set, set[:1], ".", []*dns.DNSKEY{w.zones["."].key}, denial{}); ok {
		t.Error("a signature was checked beyond the limit")
	}
	if _, err := l.ask(".", dns.TypeDNSKEY); err != nil {
		t.Fatal(err)
	}
	if _, err := l.ask(".", dns.TypeDNSKEY); err == nil {
		t.Error("a query was sent beyond the limit")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := w.v.Lookup(ctx, "a.test.", dns.TypeMX); err == nil {
		t.Error("a cancelled lookup gave an answer")
	}
}

// Cached keys end with their signatures and TTL, failures are not cached, and
// the cache is bounded.
func TestZoneCache(t *testing.T) {
	const name = "_25._tcp.mx.good.test."
	w := standardWorld(t, false)
	w.want(name, dns.TypeTLSA, 1, isSecure)
	w.queries = nil
	w.want(name, dns.TypeTLSA, 1, isSecure)
	if len(w.queries) != 1 {
		t.Errorf("second lookup sent %v, want the TLSA query only", w.queries)
	}
	for z, st := range w.v.zones {
		if ttl := st.expires.Sub(w.now); ttl > time.Hour || ttl <= 0 {
			t.Errorf("%s is cached for %v", z, ttl)
		}
	}
	// With ten minutes of the signatures left, nothing is kept for longer.
	w.v.zones = map[string]zoneState{}
	w.now = w.now.Add(50 * time.Minute)
	w.want(name, dns.TypeTLSA, 1, isSecure)
	for z, st := range w.v.zones {
		if ttl := st.expires.Sub(w.now); ttl > 10*time.Minute {
			t.Errorf("%s is cached for %v, beyond its signatures", z, ttl)
		}
	}
	// The signatures of this world expire an hour after fixedTime.
	w.now = w.now.Add(11 * time.Minute)
	w.want(name, dns.TypeTLSA, 0, isError)

	// After a key change and with new signatures the zone works again: the old
	// keys are not kept.
	old := fixedTime
	fixedTime = w.now
	defer func() { fixedTime = old }()
	fresh := standardWorld(t, false)
	fresh.v.zones = w.v.zones
	fresh.want(name, dns.TypeTLSA, 1, isSecure)

	full := New("")
	for i := range maxCacheZones {
		full.zones[fmt.Sprint(i)] = zoneState{expires: time.Now().Add(time.Hour)}
	}
	full.evict()
	if n := len(full.zones); n > maxCacheZones*3/4 {
		t.Errorf("%d zones after making room", n)
	}
}

// RFC 4034 section 6.1.
func TestCompareNames(t *testing.T) {
	order := []string{"example.", "a.example.", "yljkjljk.a.example.", "z.a.example.", "zabc.a.example.", "z.example.", "\\001.z.example.", "*.z.example.", "\\200.z.example."}
	for i := range order {
		for j := range order {
			if got := compareNames(order[i], order[j]); (got < 0) != (i < j) || (got == 0) != (i == j) {
				t.Errorf("compare(%s, %s) = %d", order[i], order[j], got)
			}
		}
	}
}

// A zone that asks for expensive hashing counts as unsigned, and only the zone
// itself can say so.
func TestExcessiveIterationsCountAsUnsigned(t *testing.T) {
	w := standardWorld(t, false)
	z := w.zones["good.test."]
	r := &dns.NSEC3{Hdr: dns.RR_Header{Name: strings.ToLower(dns.HashName("x.", dns.SHA1, 1, "")) + ".good.test.", Rrtype: dns.TypeNSEC3, Class: dns.ClassINET, Ttl: 300},
		Hash: dns.SHA1, Iterations: maxIterations + 1, HashLength: 20, NextDomain: dns.HashName("y.", dns.SHA1, 1, "")}
	w.tamper = func(name string, qtype uint16, m *dns.Msg) *dns.Msg {
		if strings.HasSuffix(name, ".good.test.") {
			return &dns.Msg{Ns: []dns.RR{r, z.sign([]dns.RR{r})}}
		}
		return m
	}
	w.want("_25._tcp.none.good.test.", dns.TypeTLSA, 0, isInsecure)
	z = w.zones["other.test."]
	w.v.zones = map[string]zoneState{}
	w.want("_25._tcp.none.good.test.", dns.TypeTLSA, 0, isError)
}

// What NSEC and NSEC3 records do and do not prove.
func TestDenialRules(t *testing.T) {
	nsec := func(owner, next string, types ...uint16) *dns.NSEC {
		return &dns.NSEC{Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeNSEC}, NextDomain: next, TypeBitMap: types}
	}
	// gap3 covers name, match3 stands for it.
	gap3 := func(name string, flags uint8) *dns.NSEC3 {
		h := dns.HashName(name, dns.SHA1, 1, "")
		first, last := "0"+h[1:], "V"+h[1:]
		return &dns.NSEC3{Hdr: dns.RR_Header{Name: first + ".z.", Rrtype: dns.TypeNSEC3}, Hash: dns.SHA1, Iterations: 1, NextDomain: last, Flags: flags}
	}
	match3 := func(name string, types ...uint16) *dns.NSEC3 {
		h := dns.HashName(name, dns.SHA1, 1, "")
		return &dns.NSEC3{Hdr: dns.RR_Header{Name: h + ".z.", Rrtype: dns.TypeNSEC3}, Hash: dns.SHA1, Iterations: 1, NextDomain: h[:30] + "VV", TypeBitMap: types}
	}
	const a, ns, soa, ds, cname, tlsa, dname = dns.TypeA, dns.TypeNS, dns.TypeSOA, dns.TypeDS, dns.TypeCNAME, dns.TypeTLSA, dns.TypeDNAME
	apex := match3("z.", soa, ns)
	one := func(n ...*dns.NSEC) denial { return denial{zone: "z.", nsec: n} }
	three := func(n ...*dns.NSEC3) denial { return denial{zone: "z.", nsec3: n} }
	for _, tc := range []struct {
		what     string
		d        denial
		name     string
		qtype    uint16
		absent   bool
		unsigned bool
	}{
		{"nothing", one(), "m.z.", tlsa, false, false},
		{"name without the type", one(nsec("m.z.", "n.z.", a)), "m.z.", tlsa, true, false},
		{"name with the type", one(nsec("m.z.", "n.z.", a, tlsa)), "m.z.", tlsa, false, false},
		{"name is an alias", one(nsec("m.z.", "n.z.", cname)), "m.z.", tlsa, false, false},
		{"parent side of a cut", one(nsec("m.z.", "n.z.", ns)), "m.z.", tlsa, false, true},
		{"signed cut", one(nsec("m.z.", "n.z.", ns, ds)), "m.z.", tlsa, false, false},
		{"child side about DS", one(nsec("m.z.", "n.z.", ns, soa)), "m.z.", ds, false, false},
		{"gap and no wildcard", one(nsec("k.z.", "n.z.", a), nsec("z.", "k.z.", soa, ns)), "m.z.", tlsa, true, false},
		{"gap, wildcard not mentioned", one(nsec("k.z.", "n.z.", a)), "m.z.", tlsa, false, false},
		{"gap, wildcard has the type", one(nsec("k.z.", "n.z.", a), nsec("*.z.", "k.z.", tlsa)), "m.z.", tlsa, false, false},
		{"gap below a cut", one(nsec("m.z.", "n.z.", ns), nsec("z.", "m.z.", soa, ns)), "x.m.z.", tlsa, false, false},
		{"gap below a DNAME", one(nsec("m.z.", "n.z.", dname), nsec("z.", "m.z.", soa, ns)), "x.m.z.", tlsa, false, false},
		{"parent of other names", one(nsec("k.z.", "a.m.z.", a)), "m.z.", tlsa, true, false},
		{"another zone", denial{zone: "y.", nsec: []*dns.NSEC{nsec("k.z.", "n.z.", a), nsec("z.", "k.z.", soa)}}, "m.z.", tlsa, false, false},

		{"3: name without the type", three(match3("m.z.", a)), "m.z.", tlsa, true, false},
		{"3: name with the type", three(match3("m.z.", tlsa)), "m.z.", tlsa, false, false},
		{"3: unsigned cut", three(match3("m.z.", ns)), "m.z.", tlsa, false, true},
		{"3: gap and no wildcard", three(apex, gap3("m.z.", 0), gap3("*.z.", 0)), "m.z.", tlsa, true, false},
		{"3: gap, wildcard has the type", three(apex, gap3("m.z.", 0), match3("*.z.", tlsa)), "m.z.", tlsa, false, false},
		{"3: no closest parent", three(gap3("m.z.", 0)), "m.z.", tlsa, false, false},
		{"3: opt-out gap", three(apex, gap3("m.z.", 1)), "m.z.", ds, true, true},
		{"3: below a cut", three(match3("m.z.", ns), gap3("x.m.z.", 1)), "x.m.z.", tlsa, false, false},
	} {
		if got := tc.d.absent(tc.name, tc.qtype); got != tc.absent {
			t.Errorf("%s: absent = %v", tc.what, got)
		}
		if got := tc.d.unsignedDelegation(tc.name); got != tc.unsigned {
			t.Errorf("%s: unsigned = %v", tc.what, got)
		}
	}
	// The gap3 records are wide, so the wildcard needs a case of its own.
	h, w := dns.HashName("m.z.", dns.SHA1, 1, ""), dns.HashName("*.z.", dns.SHA1, 1, "")
	narrow := gap3("m.z.", 0)
	narrow.Hdr.Name, narrow.NextDomain = h[:31]+"0.z.", h[:30]+"VV"
	if narrow.Cover("m.z.") && !narrow.Cover("*.z.") && three(apex, narrow).absent("m.z.", tlsa) {
		t.Errorf("3: a wildcard that is not mentioned (%s) counts as absent", w)
	}
	if !narrow.Cover("m.z.") {
		t.Error("the narrow record does not cover the name")
	}
}
