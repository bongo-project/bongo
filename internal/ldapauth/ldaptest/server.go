// Package ldaptest is a small in-process LDAP server for tests. It listens on
// loopback only, understands simple bind, search, StartTLS and unbind, and
// records every operation so a test can assert on what a client sent.
package ldaptest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"
)

// Entry is one directory entry.
type Entry struct {
	DN       string
	Password string // for simple bind; empty means the entry cannot bind
	Attrs    map[string][]string
}

// Server is a fake directory.
type Server struct {
	// CAFile is a PEM file that verifies the server certificate.
	CAFile string
	// URL is the ldaps:// or ldap:// URL clients dial.
	URL string

	mu          sync.Mutex
	entries     []Entry
	ops         []string
	refuseTLS   bool
	ln          net.Listener
	tlsCfg      *tls.Config
	implicitTLS bool
	conns       map[net.Conn]struct{}
	wg          sync.WaitGroup
	stallTLS    bool
	ignoreQuery bool
	limits      []int64
	timeLimits  []int64
	done        chan struct{}
	closeOnce   sync.Once
}

// Option customises a server.
type Option func(*Server)

// WithStartTLS serves plain ldap:// that upgrades on StartTLS instead of
// ldaps://.
func WithStartTLS() Option { return func(s *Server) { s.implicitTLS = false } }

// WithStallAfterStartTLS serves plain ldap:// that answers StartTLS with
// success and then never takes part in the TLS handshake, until Close.
func WithStallAfterStartTLS() Option {
	return func(s *Server) { s.implicitTLS = false; s.stallTLS = true }
}

// WithIgnoreFilter makes the server answer every search with every entry in
// scope, whatever the filter says. It models a server that applies a filter
// loosely, so a test can prove the client checks what comes back.
func WithIgnoreFilter() Option { return func(s *Server) { s.ignoreQuery = true } }

// New starts a server on a loopback port and stops it when the test ends. It
// serves ldaps:// unless WithStartTLS is given.
func New(t *testing.T, entries []Entry, opts ...Option) *Server {
	t.Helper()
	s := &Server{entries: entries, implicitTLS: true, conns: map[net.Conn]struct{}{}, done: make(chan struct{})}
	for _, o := range opts {
		o(s)
	}
	dir := t.TempDir()
	s.CAFile, s.tlsCfg = makeTLS(t, dir)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s.ln = ln
	scheme := "ldap"
	if s.implicitTLS {
		scheme = "ldaps"
	}
	s.URL = scheme + "://" + ln.Addr().String()
	s.wg.Add(1)
	go s.accept()
	t.Cleanup(s.Close)
	return s
}

// Close stops the server and drops every connection.
func (s *Server) Close() {
	s.closeOnce.Do(func() { close(s.done) })
	s.mu.Lock()
	if s.ln != nil {
		_ = s.ln.Close()
	}
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

// RefuseStartTLS makes the server answer the StartTLS request with an error.
func (s *Server) RefuseStartTLS() {
	s.mu.Lock()
	s.refuseTLS = true
	s.mu.Unlock()
}

// SetEntries replaces the directory content.
func (s *Server) SetEntries(e []Entry) {
	s.mu.Lock()
	s.entries = e
	s.mu.Unlock()
}

// Ops returns the recorded operations in order: "starttls", "bind:<dn>:pw",
// "bind:<dn>:nopw", "search:<base>:<scope>:<filter>", "unbind".
func (s *Server) Ops() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ops...)
}

// SizeLimits returns the size limit of every search received, in order.
func (s *Server) SizeLimits() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.limits...)
}

// TimeLimits returns the time limit (seconds) of every search received, in
// order.
func (s *Server) TimeLimits() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.timeLimits...)
}

// ResetOps clears the log.
func (s *Server) ResetOps() {
	s.mu.Lock()
	s.ops = nil
	s.limits = nil
	s.timeLimits = nil
	s.mu.Unlock()
}

func (s *Server) record(op string) {
	s.mu.Lock()
	s.ops = append(s.ops, op)
	s.mu.Unlock()
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				_ = c.Close()
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
			}()
			if s.implicitTLS {
				tc := tls.Server(c, s.tlsCfg)
				if tc.Handshake() != nil {
					return
				}
				s.serve(tc, true)
				return
			}
			s.serve(c, false)
		}()
	}
}

const maxPacket = 1 << 20

func (s *Server) serve(conn net.Conn, secure bool) {
	for {
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		// Bound the read: the announced length is checked by the library
		// against ber.MaxPacketLengthBytes, and the reader is limited too.
		pkt, err := ber.ReadPacket(io.LimitReader(conn, maxPacket))
		if err != nil || len(pkt.Children) < 2 {
			return
		}
		id := pkt.Children[0].Value
		op := pkt.Children[1]
		switch op.Tag {
		case ldap.ApplicationBindRequest:
			s.handleBind(conn, id, op)
		case ldap.ApplicationSearchRequest:
			s.handleSearch(conn, id, op)
		case ldap.ApplicationUnbindRequest:
			s.record("unbind")
			return
		case ldap.ApplicationExtendedRequest:
			if secure {
				write(conn, result(id, ldap.ApplicationExtendedResponse, ldap.LDAPResultOperationsError))
				continue
			}
			s.mu.Lock()
			refuse := s.refuseTLS
			s.mu.Unlock()
			s.record("starttls")
			if refuse {
				write(conn, result(id, ldap.ApplicationExtendedResponse, ldap.LDAPResultUnavailable))
				continue
			}
			write(conn, result(id, ldap.ApplicationExtendedResponse, ldap.LDAPResultSuccess))
			if s.stallTLS {
				<-s.done
				return
			}
			tc := tls.Server(conn, s.tlsCfg)
			if tc.Handshake() != nil {
				return
			}
			conn = tc
			secure = true
		default:
			return
		}
	}
}

func result(id any, tag ber.Tag, code uint16) *ber.Packet {
	msg := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	msg.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, "id"))
	r := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "result")
	r.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, int64(code), "code"))
	r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "diagnostic"))
	msg.AppendChild(r)
	return msg
}

// content returns a primitive's bytes as a string: universal types keep them
// in ByteValue, context-specific ones (a bind password, a filter value) only
// in Data.
func content(p *ber.Packet) string {
	if len(p.ByteValue) > 0 {
		return string(p.ByteValue)
	}
	if p.Data != nil {
		return p.Data.String()
	}
	return ""
}

func write(w io.Writer, p *ber.Packet) { _, _ = w.Write(p.Bytes()) }

func (s *Server) handleBind(conn net.Conn, id any, op *ber.Packet) {
	if len(op.Children) < 3 {
		write(conn, result(id, ldap.ApplicationBindResponse, ldap.LDAPResultProtocolError))
		return
	}
	dn := content(op.Children[1])
	pw := content(op.Children[2])
	if pw == "" {
		s.record("bind:" + dn + ":nopw")
	} else {
		s.record("bind:" + dn + ":pw")
	}
	// Like many real servers, an empty password with a DN is an
	// unauthenticated bind and succeeds.
	if pw == "" {
		write(conn, result(id, ldap.ApplicationBindResponse, ldap.LDAPResultSuccess))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if strings.EqualFold(e.DN, dn) && e.Password != "" && e.Password == pw {
			write(conn, result(id, ldap.ApplicationBindResponse, ldap.LDAPResultSuccess))
			return
		}
	}
	write(conn, result(id, ldap.ApplicationBindResponse, ldap.LDAPResultInvalidCredentials))
}

func (s *Server) handleSearch(conn net.Conn, id any, op *ber.Packet) {
	if len(op.Children) < 8 {
		write(conn, result(id, ldap.ApplicationSearchResultDone, ldap.LDAPResultProtocolError))
		return
	}
	base := content(op.Children[0])
	scope := op.Children[1].Value
	sizeLimit, _ := op.Children[3].Value.(int64)
	timeLimit, _ := op.Children[4].Value.(int64)
	filterPkt := op.Children[6]
	text, _ := ldap.DecompileFilter(filterPkt)
	var want []string
	for _, a := range op.Children[7].Children {
		want = append(want, content(a))
	}
	s.record("search:" + base + ":" + scopeName(scope) + ":" + text)
	s.mu.Lock()
	s.limits = append(s.limits, sizeLimit)
	s.timeLimits = append(s.timeLimits, timeLimit)
	s.mu.Unlock()

	s.mu.Lock()
	baseExists := false
	for _, e := range s.entries {
		if strings.EqualFold(e.DN, base) || strings.HasSuffix(strings.ToLower(e.DN), ","+strings.ToLower(base)) {
			baseExists = true
			break
		}
	}
	if !baseExists {
		// As a real server: searching under a base that does not exist is
		// noSuchObject, not an empty result.
		s.mu.Unlock()
		write(conn, result(id, ldap.ApplicationSearchResultDone, ldap.LDAPResultNoSuchObject))
		return
	}
	var hits []Entry
	for _, e := range s.entries {
		if !inScope(e.DN, base, scope) {
			continue
		}
		if s.ignoreQuery || matches(filterPkt, e) {
			hits = append(hits, e)
		}
	}
	s.mu.Unlock()
	if sizeLimit > 0 && int64(len(hits)) > sizeLimit {
		hits = hits[:sizeLimit]
		for _, e := range hits {
			write(conn, entryPacket(id, e, want))
		}
		write(conn, result(id, ldap.ApplicationSearchResultDone, ldap.LDAPResultSizeLimitExceeded))
		return
	}
	for _, e := range hits {
		write(conn, entryPacket(id, e, want))
	}
	write(conn, result(id, ldap.ApplicationSearchResultDone, ldap.LDAPResultSuccess))
}

func scopeName(v any) string {
	switch v {
	case int64(0):
		return "base"
	case int64(1):
		return "one"
	default:
		return "sub"
	}
}

func inScope(dn, base string, scope any) bool {
	dn, base = strings.ToLower(dn), strings.ToLower(base)
	switch scope {
	case int64(0):
		return dn == base
	default:
		return dn == base || strings.HasSuffix(dn, ","+base)
	}
}

func entryPacket(id any, e Entry, want []string) *ber.Packet {
	msg := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	msg.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, "id"))
	r := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldap.ApplicationSearchResultEntry, nil, "entry")
	r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, e.DN, "dn"))
	attrs := ber.NewSequence("attributes")
	for name, vals := range e.Attrs {
		if len(want) > 0 && !containsFold(want, name) {
			continue
		}
		a := ber.NewSequence("attribute")
		a.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, name, "type"))
		set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "vals")
		for _, v := range vals {
			set.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "val"))
		}
		a.AppendChild(set)
		attrs.AppendChild(a)
	}
	r.AppendChild(attrs)
	msg.AppendChild(r)
	return msg
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// matches evaluates and, or, not, equality and presence filters against the
// attribute values, case-insensitively. The values are the decoded ones, so a
// login with * in it matches only literally, as on a real server.
func matches(p *ber.Packet, e Entry) bool {
	switch p.Tag {
	case 0:
		for _, c := range p.Children {
			if !matches(c, e) {
				return false
			}
		}
		return true
	case 1:
		for _, c := range p.Children {
			if matches(c, e) {
				return true
			}
		}
		return false
	case 2:
		return len(p.Children) == 1 && !matches(p.Children[0], e)
	case 3:
		if len(p.Children) != 2 {
			return false
		}
		attr := content(p.Children[0])
		val := content(p.Children[1])
		for k, vs := range e.Attrs {
			if !strings.EqualFold(k, attr) {
				continue
			}
			for _, v := range vs {
				if strings.EqualFold(v, val) {
					return true
				}
			}
		}
		return false
	case 4:
		return matchSubstring(p, e)
	case 7:
		attr := content(p)
		for k, vs := range e.Attrs {
			if strings.EqualFold(k, attr) && len(vs) > 0 {
				return true
			}
		}
		return false
	}
	return false
}

// matchSubstring evaluates a substring filter: an optional initial part, any
// number of middle parts in order and an optional final part, compared
// case-insensitively against each value of the attribute.
func matchSubstring(p *ber.Packet, e Entry) bool {
	if len(p.Children) != 2 {
		return false
	}
	attr := content(p.Children[0])
	for k, vs := range e.Attrs {
		if !strings.EqualFold(k, attr) {
			continue
		}
		for _, v := range vs {
			if substringOK(strings.ToLower(v), p.Children[1].Children) {
				return true
			}
		}
	}
	return false
}

func substringOK(v string, parts []*ber.Packet) bool {
	var final string
	hasFinal := false
	for i, part := range parts {
		sub := strings.ToLower(content(part))
		switch part.Tag {
		case 0: // initial
			if i != 0 || !strings.HasPrefix(v, sub) {
				return false
			}
			v = v[len(sub):]
		case 1: // any
			at := strings.Index(v, sub)
			if at < 0 {
				return false
			}
			v = v[at+len(sub):]
		case 2: // final
			final, hasFinal = sub, true
		default:
			return false
		}
	}
	return !hasFinal || strings.HasSuffix(v, final)
}

// makeTLS writes a CA to dir and returns its path with a server config whose
// certificate covers 127.0.0.1 and localhost.
func makeTLS(t *testing.T, dir string) (string, *tls.Config) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ldaptest CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, ca, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_ = pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	path := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}},
	}
}
