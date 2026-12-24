package smtp

import (
	"context"
	"crypto/x509"
	"sort"
	"strings"

	"github.com/miekg/dns"

	"github.com/bongo-project/bongo/internal/dnssec"
)

// daneResolver authenticates DANE TLSA records for outbound SMTP (RFC 7672)
// using the in-process DNSSEC validator.
type daneResolver struct {
	v *dnssec.Validator
}

func newDANEResolver(resolver string) *daneResolver {
	if resolver == "" {
		resolver = "1.1.1.1:53"
	}
	return &daneResolver{v: dnssec.New(resolver)}
}

// secureMX looks a domain's MX hosts up with DNSSEC, in order of preference.
// secure false means that the domain is proven to be unsigned: DANE does not
// apply and the caller asks the system resolver. An error means that the answer
// could be shown to be neither, and delivery must wait (RFC 7672 section 2.1.1).
func (d *daneResolver) secureMX(ctx context.Context, domain string) (hosts []string, secure bool, err error) {
	rrs, secure, err := d.v.Lookup(ctx, domain, dns.TypeMX)
	if err != nil || !secure {
		return nil, false, err
	}
	if len(rrs) == 0 {
		return []string{domain}, true, nil // implicit MX (RFC 5321 section 5.1)
	}
	mxs := make([]*dns.MX, 0, len(rrs))
	for _, rr := range rrs {
		if mx, ok := rr.(*dns.MX); ok {
			mxs = append(mxs, mx)
		}
	}
	sort.SliceStable(mxs, func(i, j int) bool { return mxs[i].Preference < mxs[j].Preference })
	for _, mx := range mxs {
		hosts = append(hosts, strings.TrimSuffix(mx.Mx, "."))
	}
	return hosts, true, nil
}

// tlsaFor returns the DNSSEC-secure TLSA records for an MX host's SMTP port
// (_25._tcp.<host>). None without an error means that the host is proven to
// publish none or to be in an unsigned zone, so DANE does not apply. With an
// error the host must not be used (RFC 7672 section 2.2).
func (d *daneResolver) tlsaFor(ctx context.Context, mxHost string) ([]*dns.TLSA, error) {
	rrs, secure, err := d.v.Lookup(ctx, "_25._tcp."+dns.Fqdn(mxHost), dns.TypeTLSA)
	if err != nil || !secure {
		return nil, err
	}
	var out []*dns.TLSA
	for _, rr := range rrs {
		if t, ok := rr.(*dns.TLSA); ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// tlsaMatches reports whether the presented certificate chain is authenticated
// by a TLSA record. Only the DANE usages recommended for SMTP are honoured.
// DANE-EE (3) pins the server certificate itself. DANE-TA (2) names an issuer:
// the server certificate must chain to it and be valid for one of names (RFC
// 7672 section 3.2.2), because anyone can append a public CA certificate to a
// chain. PKIX usages (0/1) are ignored per RFC 7672 section 3.1.3.
func tlsaMatches(tlsa []*dns.TLSA, chain []*x509.Certificate, names ...string) bool {
	if len(chain) == 0 {
		return false
	}
	anchors, rest := x509.NewCertPool(), x509.NewCertPool()
	found := false
	for i, c := range chain {
		anchor := false
		for _, t := range tlsa {
			switch {
			case t.Usage == 3 && i == 0 && t.Verify(c) == nil:
				return true
			case t.Usage == 2 && t.Verify(c) == nil:
				anchor = true
			}
		}
		if anchor {
			anchors.AddCert(c)
			found = true
		} else if i > 0 {
			rest.AddCert(c)
		}
	}
	if !found {
		return false
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, err := chain[0].Verify(x509.VerifyOptions{DNSName: name, Roots: anchors, Intermediates: rest}); err == nil {
			return true
		}
	}
	return false
}
