package smtp

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"

	"github.com/miekg/dns"
)

type issued struct {
	cert *x509.Certificate
	key  crypto.Signer
}

func issue(t *testing.T, parent *issued, ca bool, names ...string) *issued {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "test"}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: ca, BasicConstraintsValid: true,
	}
	if ca {
		tmpl.Subject.CommonName = tmpl.SerialNumber.String()
		tmpl.KeyUsage = x509.KeyUsageCertSign
	}
	signer, by := tmpl, crypto.Signer(key)
	if parent != nil {
		signer, by = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, key.Public(), by)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &issued{cert, key}
}

// A trust-anchor record names an issuer: the server certificate must come from
// it and be for this host. That the public CA certificate is in the chain
// proves nothing.
func TestTLSATrustAnchor(t *testing.T) {
	const host, domain = "mx.example.com", "example.com"
	root := issue(t, nil, true)
	inter := issue(t, root, true)
	leaf := issue(t, inter, false, host)
	record := func(usage int, c *x509.Certificate) []*dns.TLSA {
		r := &dns.TLSA{Hdr: dns.RR_Header{Name: "_25._tcp.mx.example.com.", Rrtype: dns.TypeTLSA}}
		if err := r.Sign(usage, 1, 1, c); err != nil {
			t.Fatal(err)
		}
		return []*dns.TLSA{r}
	}
	chain := func(cs ...*issued) (out []*x509.Certificate) {
		for _, c := range cs {
			out = append(out, c.cert)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		tlsa  []*dns.TLSA
		chain []*x509.Certificate
		want  bool
	}{
		{"issued by the pinned root", record(2, root.cert), chain(leaf, inter, root), true},
		{"issued by the pinned intermediate", record(2, inter.cert), chain(leaf, inter), true},
		{"for the recipient domain", record(2, root.cert), chain(issue(t, root, false, domain), root), true},
		{"self-signed with the pinned CA appended", record(2, root.cert), chain(issue(t, nil, false, host), inter, root), false},
		{"another CA with the pinned CA appended", record(2, root.cert), chain(issue(t, issue(t, nil, true), false, host), root), false},
		{"issued for another host", record(2, root.cert), chain(issue(t, root, false, "evil.example.net"), root), false},
		{"pinned leaf of any name", record(3, leaf.cert), chain(leaf), true},
		{"pinned leaf not first", record(3, leaf.cert), chain(issue(t, nil, false, host), leaf), false},
	} {
		if got := tlsaMatches(tc.tlsa, tc.chain, host, domain); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
