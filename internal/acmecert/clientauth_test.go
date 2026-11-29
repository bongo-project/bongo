package acmecert_test

import (
	"crypto/tls"
	"crypto/x509"
	"testing"

	"golang.org/x/crypto/acme"

	"github.com/bongo-project/bongo/internal/acmecert"
)

// A TLS-ALPN-01 probe is never asked for a client certificate, even when the
// base config asks every browser for one.
func TestTLSConfigProbeGetsNoClientAuth(t *testing.T) {
	base := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequestClientCert,
		ClientCAs:  x509.NewCertPool(),
	}
	cfg := acmecert.TLSConfig(base, newMemStore(), testDomains, func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return nil, nil
	})
	if cfg.ClientAuth != tls.RequestClientCert {
		t.Fatalf("a normal hello must keep the base client auth, got %v", cfg.ClientAuth)
	}
	probe, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{SupportedProtos: []string{acme.ALPNProto}})
	if err != nil || probe == nil {
		t.Fatalf("probe config: %v %v", probe, err)
	}
	if probe.ClientAuth != tls.NoClientCert || probe.ClientCAs != nil {
		t.Fatalf("probe asks for a client certificate: auth %v, CAs set %v", probe.ClientAuth, probe.ClientCAs != nil)
	}
	other, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{SupportedProtos: []string{"h2", "http/1.1"}})
	if err != nil || other != nil {
		t.Fatalf("a browser hello must use the base config, got %v %v", other, err)
	}
}
