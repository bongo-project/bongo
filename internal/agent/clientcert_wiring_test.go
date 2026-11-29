package agent

import (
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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func clientCertTestCert(t *testing.T, tmpl, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key, der
}

// With web.client_ca set the real web listener asks browsers for a client
// certificate, completes the handshake whatever they present (an expired
// certificate included), offers the certificate button, and answers a login
// that presents nothing like any other refusal.
func TestClientCertThroughTheProductionRouter(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	ca, caKey, caDER := clientCertTestCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}, nil, nil)
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	_, srvKey, srvDER := clientCertTestCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, nil, nil)
	keyDER, err := x509.MarshalPKCS8PrivateKey(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "web.pem"), filepath.Join(dir, "web.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := peerRunConfig(t, "127.0.0.1", "127.0.0.1")
	cfg.Web.PlainHTTP = false
	cfg.Web.HTTPSRedirect = false
	cfg.Web.TLS.CertFile, cfg.Web.TLS.KeyFile = certPath, keyPath
	cfg.Web.ClientCA = caPath
	_, stop := runAgentUntilReady(t, cfg)
	defer stop()
	base := "https://127.0.0.1:" + strconv.Itoa(cfg.Web.Port)

	var asked atomic.Int32
	var sawCA atomic.Bool
	_, expiredKey, expiredLeafDER := clientCertTestCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(4), Subject: pkix.Name{CommonName: "old"},
		NotBefore: now.Add(-48 * time.Hour), NotAfter: now.Add(-24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca, caKey)
	client := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // loopback test server
			GetClientCertificate: func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
				asked.Add(1)
				for _, name := range info.AcceptableCAs {
					if string(name) == string(ca.RawSubject) {
						sawCA.Store(true)
					}
				}
				return &tls.Certificate{Certificate: [][]byte{expiredLeafDER}, PrivateKey: expiredKey}, nil
			},
		}},
	}

	resp, err := client.Get(base + "/login")
	if err != nil {
		t.Fatalf("an expired client certificate broke the handshake: %v", err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "/login/certificate") {
		t.Fatalf("login page status %d, button present %v", resp.StatusCode, strings.Contains(string(page), "/login/certificate"))
	}
	if asked.Load() == 0 || !sawCA.Load() {
		t.Errorf("listener did not request a certificate naming the CA (asked %d, saw CA %v)", asked.Load(), sawCA.Load())
	}

	post := func(origin string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, base+"/login/certificate", strings.NewReader(url.Values{"email": {"nobody@localhost"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
	if code, _ := post("https://evil.example"); code != http.StatusForbidden {
		t.Errorf("cross-origin certificate login = %d, want 403", code)
	}
	code, body := post(base)
	if code != http.StatusOK || !strings.Contains(body, "Invalid email or password.") {
		t.Errorf("unknown user with an expired certificate = %d, want the shared refusal page", code)
	}
}
