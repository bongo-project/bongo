package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestCert(t *testing.T, name string, isCA bool) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateClientCA(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, []byte("not pem\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		path    func(t *testing.T) string
		proxy   bool
		plain   bool
		wantErr string
	}{
		{"unset", func(*testing.T) string { return "" }, false, false, ""},
		{"ok bundle", func(t *testing.T) string { return writeTestCert(t, "ca.pem", true) }, false, false, ""},
		{"behind proxy", func(t *testing.T) string { return writeTestCert(t, "ca.pem", true) }, true, false, "behind_tls_proxy"},
		{"plain http", func(t *testing.T) string { return writeTestCert(t, "ca.pem", true) }, false, true, "plain_http"},
		{"missing file", func(*testing.T) string { return filepath.Join(dir, "none.pem") }, false, false, "web.client_ca"},
		{"no certificate", func(*testing.T) string { return empty }, false, false, "no CA certificate"},
		{"not a CA", func(t *testing.T) string { return writeTestCert(t, "leaf.pem", false) }, false, false, "not a CA"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Defaults()
			c.Web.ClientCA = tt.path(t)
			c.Web.BehindTLSProxy = tt.proxy
			c.Web.PlainHTTP = tt.plain
			err := c.validateClientCA()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestClientCADefaultUnset(t *testing.T) {
	if Defaults().Web.ClientCA != "" {
		t.Fatal("web.client_ca must default to empty")
	}
	pool, err := Defaults().LoadClientCAPool()
	if pool != nil || err != nil {
		t.Fatalf("unset key: pool %v err %v", pool, err)
	}
}
