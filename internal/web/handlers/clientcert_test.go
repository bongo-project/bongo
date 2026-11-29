package handlers

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/security"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// --- certificate fixtures ---

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

var certSerial int64 = 100

var certSerialMu sync.Mutex

func nextSerial() *big.Int {
	certSerialMu.Lock()
	defer certSerialMu.Unlock()
	certSerial++
	return big.NewInt(certSerial)
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          nextSerial(),
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             time.Now().Add(-48 * time.Hour),
		NotAfter:              time.Now().Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

type leafOpts struct {
	cn      string
	expired bool
	eku     []x509.ExtKeyUsage // nil means client auth
}

func (ca *testCA) issue(t *testing.T, o leafOpts) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if o.cn == "" {
		o.cn = "alice"
	}
	eku := o.eku
	if eku == nil {
		eku = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	notBefore, notAfter := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	if o.expired {
		notBefore, notAfter = time.Now().Add(-48*time.Hour), time.Now().Add(-24*time.Hour)
	}
	tmpl := &x509.Certificate{
		SerialNumber: nextSerial(),
		Subject:      pkix.Name{CommonName: o.cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  eku,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func leafOf(t *testing.T, c tls.Certificate) *x509.Certificate {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// withPeer returns r carrying a TLS connection state that presents c.
func withPeer(r *http.Request, c *tls.Certificate) *http.Request {
	if c == nil {
		r.TLS = &tls.ConnectionState{}
		return r
	}
	leaf, _ := x509.ParseCertificate(c.Certificate[0])
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}
	return r
}

// --- certificate login ---

type certAuth struct {
	mu       sync.Mutex
	users    map[string]string
	profiles map[string]*bongov1.UserProfile
	bcrypt   int
}

func (a *certAuth) Authenticate(string, string) (string, error) {
	a.mu.Lock()
	a.bcrypt++
	a.mu.Unlock()
	return "", auth.ErrBadCredentials
}

func (a *certAuth) LookupProfile(username string) (string, *bongov1.UserProfile, error) {
	id, ok := a.users[username]
	if !ok {
		return "", nil, auth.ErrBadCredentials
	}
	return id, proto.Clone(a.profiles[id]).(*bongov1.UserProfile), nil
}

type recordingLimiter struct {
	mu        sync.Mutex
	failures  int
	successes int
}

func (l *recordingLimiter) RecordFailure(string, string) { l.mu.Lock(); l.failures++; l.mu.Unlock() }
func (l *recordingLimiter) Succeed(string, string)       { l.mu.Lock(); l.successes++; l.mu.Unlock() }

func TestCertificateLogin(t *testing.T) {
	ca := sharedCA(t)
	other := newTestCA(t)
	good := ca.issue(t, leafOpts{})
	expired := ca.issue(t, leafOpts{expired: true})
	foreign := other.issue(t, leafOpts{})
	serverOnly := ca.issue(t, leafOpts{eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	unregistered := ca.issue(t, leafOpts{cn: "mallory"})

	reg := func(cs ...tls.Certificate) []*bongov1.ClientCertificate {
		var out []*bongov1.ClientCertificate
		for _, c := range cs {
			out = append(out, &bongov1.ClientCertificate{Sha256: certFingerprint(leafOf(t, c))})
		}
		return out
	}
	base := func(mod func(p *bongov1.UserProfile)) *bongov1.UserProfile {
		p := &bongov1.UserProfile{Email: "alice@example.com", ClientCertificates: reg(good, expired, foreign, serverOnly)}
		if mod != nil {
			mod(p)
		}
		return p
	}

	tests := []struct {
		name    string
		email   string
		profile *bongov1.UserProfile
		cert    *tls.Certificate
		noTLS   bool
		header  bool
		ok      bool
		twoFA   bool
	}{
		{name: "no tls", email: "alice@example.com", profile: base(nil), noTLS: true},
		{name: "no certificate", email: "alice@example.com", profile: base(nil)},
		{name: "forged header without tls", email: "alice@example.com", profile: base(nil), noTLS: true, header: true},
		{name: "unknown email", email: "nobody@example.com", profile: base(nil), cert: &good},
		{name: "unregistered", email: "alice@example.com", profile: base(nil), cert: &unregistered},
		{name: "expired", email: "alice@example.com", profile: base(nil), cert: &expired},
		{name: "wrong CA", email: "alice@example.com", profile: base(nil), cert: &foreign},
		{name: "no client auth usage", email: "alice@example.com", profile: base(nil), cert: &serverOnly},
		{name: "disabled", email: "alice@example.com", profile: base(func(p *bongov1.UserProfile) { p.Disabled = true }), cert: &good},
		{name: "resource", email: "alice@example.com", profile: base(func(p *bongov1.UserProfile) { p.Kind = "resource" }), cert: &good},
		{name: "shared", email: "alice@example.com", profile: base(func(p *bongov1.UserProfile) { p.Kind = "shared" }), cert: &good},
		{name: "directory", email: "alice@example.com", profile: base(func(p *bongov1.UserProfile) { p.AuthSource = auth.AuthSourceLDAP }), cert: &good},
		{name: "web switched off", email: "alice@example.com", profile: base(func(p *bongov1.UserProfile) { p.DisabledFeatures = []string{store.FeatureWeb} }), cert: &good},
		{name: "success", email: "alice@example.com", profile: base(nil), cert: &good, ok: true},
		{name: "success with 2fa", email: "alice@example.com", profile: base(func(p *bongov1.UserProfile) {
			p.TotpEnabled, p.TotpSecret = true, []byte("secret")
		}), cert: &good, ok: true, twoFA: true},
	}

	var refusalBody []byte
	var refusalStatus int
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ath := &certAuth{
				users:    map[string]string{"alice@example.com": "u-alice"},
				profiles: map[string]*bongov1.UserProfile{"u-alice": tt.profile},
			}
			lim := &recordingLimiter{}
			h := NewAuthHandler(ath, throttleSessionSecret)
			h.SetRateLimiter(lim)
			h.SetClientCertPool(ca.pool)

			form := url.Values{"email": {tt.email}, "password": {"ignored"}}
			req := httptest.NewRequest(http.MethodPost, "/login/certificate", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.RemoteAddr = throttleTestIP
			if tt.header {
				req.Header.Set("X-SSL-Client-Cert", "anything")
				req.Header.Set("X-SSL-Client-Verify", "SUCCESS")
				req.Header.Set("X-Forwarded-Tls-Client-Cert", "anything")
			}
			if !tt.noTLS {
				req = withPeer(req, tt.cert)
			}
			rr := httptest.NewRecorder()
			h.CertificateLogin(rr, req)

			if ath.bcrypt != 0 {
				t.Error("a password check ran")
			}
			if tt.ok {
				wantSuccess := 1
				if tt.twoFA {
					wantSuccess = 0 // forgiven only after the code
				}
				if lim.failures != 0 || lim.successes != wantSuccess {
					t.Errorf("limiter failures %d successes %d", lim.failures, lim.successes)
				}
				if rr.Code != http.StatusSeeOther {
					t.Fatalf("status %d, want 303", rr.Code)
				}
				var session, pending bool
				for _, c := range rr.Result().Cookies() {
					if c.Name == "bongo_session" && c.Value != "" {
						session = true
					} else if c.Value != "" {
						pending = true
					}
				}
				if tt.twoFA {
					if rr.Header().Get("Location") != "/login/2fa" || session || !pending {
						t.Errorf("2fa: location %q session %v pending %v", rr.Header().Get("Location"), session, pending)
					}
				} else if !session {
					t.Error("no session cookie")
				}
				return
			}
			if lim.failures != 1 {
				t.Errorf("RecordFailure calls = %d, want 1", lim.failures)
			}
			for _, c := range rr.Result().Cookies() {
				if c.Value != "" {
					t.Errorf("refusal set cookie %s", c.Name)
				}
			}
			body := rr.Body.Bytes()
			if refusalBody == nil {
				refusalBody, refusalStatus = body, rr.Code
			}
			if rr.Code != refusalStatus || !bytes.Equal(body, refusalBody) {
				t.Errorf("refusal differs from the first one: status %d (want %d), bodies equal %v", rr.Code, refusalStatus, bytes.Equal(body, refusalBody))
			}
			if !strings.Contains(string(body), "Invalid email or password.") {
				t.Error("refusal does not use the shared wrong-password message")
			}
		})
	}
}

// sharedCA is the CA the handlers under test trust, made once per package.
var (
	loginCAOnce sync.Once
	loginCA     *testCA
)

func sharedCA(t *testing.T) *testCA {
	t.Helper()
	loginCAOnce.Do(func() { loginCA = newTestCA(t) })
	return loginCA
}

func TestCertificateLoginOffIs404(t *testing.T) {
	h := NewAuthHandler(&certAuth{}, throttleSessionSecret)
	rr := httptest.NewRecorder()
	h.CertificateLogin(rr, httptest.NewRequest(http.MethodPost, "/login/certificate", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rr.Code)
	}
}

// The login page carries the certificate button from configuration alone.
func TestLoginPageButtonIsConstant(t *testing.T) {
	get := func(pool *x509.CertPool, withCert bool) string {
		h := NewAuthHandler(&certAuth{}, throttleSessionSecret)
		h.SetClientCertPool(pool)
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		if withCert {
			c := sharedCA(t).issue(t, leafOpts{})
			req = withPeer(req, &c)
		}
		rr := httptest.NewRecorder()
		h.LoginPage(rr, req)
		return rr.Body.String()
	}
	on, onCert := get(sharedCA(t).pool, false), get(sharedCA(t).pool, true)
	if !strings.Contains(on, "/login/certificate") || on != onCert {
		t.Error("with client_ca set the page must offer the button and not depend on the request")
	}
	if strings.Contains(get(nil, false), "/login/certificate") {
		t.Error("button shown with client_ca unset")
	}
}

// --- register and remove ---

func certEnv(t *testing.T, twoFA bool) (*reauthEnv, *testCA) {
	t.Helper()
	env := newReauthEnv(t, twoFA, 50)
	ca := sharedCA(t)
	env.security.SetClientCertPool(ca.pool)
	return env, ca
}

func certPost(env *reauthEnv, path string, form url.Values, c *tls.Certificate, h http.HandlerFunc) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = throttleTestIP
	req = withPeer(req, c)
	req = req.WithContext(middleware.WithUserContext(req.Context(), reauthUserID, reauthEmail))
	rr := httptest.NewRecorder()
	h(rr, req)
	return rr
}

func TestAddClientCert(t *testing.T) {
	ca := sharedCA(t)
	good := ca.issue(t, leafOpts{cn: "alice\x00 laptop"})
	expired := ca.issue(t, leafOpts{expired: true})
	foreign := newTestCA(t).issue(t, leafOpts{})

	t.Run("registers a presented certificate", func(t *testing.T) {
		env, _ := certEnv(t, false)
		rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert)
		if rr.Code != http.StatusSeeOther || !strings.Contains(rr.Header().Get("Location"), "client-cert-added") {
			t.Fatalf("status %d location %q", rr.Code, rr.Header().Get("Location"))
		}
		got := env.store.profile(t).ClientCertificates
		if len(got) != 1 || !bytes.Equal(got[0].Sha256, certFingerprint(leafOf(t, good))) {
			t.Fatalf("stored %v", got)
		}
		if strings.ContainsRune(got[0].Subject, 0) || got[0].Subject != "alice laptop" {
			t.Errorf("subject %q not sanitised", got[0].Subject)
		}
	})

	t.Run("with 2fa needs the code", func(t *testing.T) {
		env, _ := certEnv(t, true)
		rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert)
		if len(env.store.profile(t).ClientCertificates) != 0 || !strings.Contains(rr.Header().Get("Location"), "security-invalid-auth-code") {
			t.Fatalf("registered without a code: %q", rr.Header().Get("Location"))
		}
		rr = certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}, "totp_code": {totpNow(t)}}, &good, env.security.AddClientCert)
		if len(env.store.profile(t).ClientCertificates) != 1 {
			t.Fatalf("not registered with a code: %q", rr.Header().Get("Location"))
		}
	})

	t.Run("wrong password", func(t *testing.T) {
		env, _ := certEnv(t, false)
		rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"wrong"}}, &good, env.security.AddClientCert)
		if env.store.writes != 0 || !strings.Contains(rr.Header().Get("Location"), "security-invalid-password") {
			t.Fatalf("writes %d location %q", env.store.writes, rr.Header().Get("Location"))
		}
		certPost(env, "/settings/security/client-certs", url.Values{}, &good, env.security.AddClientCert)
		if env.store.writes != 0 {
			t.Fatal("registered without a password")
		}
	})

	for name, c := range map[string]*tls.Certificate{"expired": &expired, "wrong CA": &foreign, "none presented": nil} {
		t.Run("refuses "+name, func(t *testing.T) {
			env, _ := certEnv(t, false)
			rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, c, env.security.AddClientCert)
			if env.store.writes != 0 || !strings.Contains(rr.Header().Get("Location"), "client-cert-invalid") {
				t.Fatalf("writes %d location %q", env.store.writes, rr.Header().Get("Location"))
			}
		})
	}

	t.Run("refuses a duplicate", func(t *testing.T) {
		env, _ := certEnv(t, false)
		certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert)
		rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert)
		if len(env.store.profile(t).ClientCertificates) != 1 || !strings.Contains(rr.Header().Get("Location"), "client-cert-duplicate") {
			t.Fatalf("location %q", rr.Header().Get("Location"))
		}
	})

	t.Run("refuses a sixth", func(t *testing.T) {
		env, _ := certEnv(t, false)
		for range store.MaxClientCertificates {
			c := ca.issue(t, leafOpts{})
			if rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &c, env.security.AddClientCert); !strings.Contains(rr.Header().Get("Location"), "client-cert-added") {
				t.Fatalf("location %q", rr.Header().Get("Location"))
			}
		}
		c := ca.issue(t, leafOpts{})
		rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &c, env.security.AddClientCert)
		if n := len(env.store.profile(t).ClientCertificates); n != store.MaxClientCertificates || !strings.Contains(rr.Header().Get("Location"), "client-cert-limit") {
			t.Fatalf("count %d location %q", n, rr.Header().Get("Location"))
		}
	})

	t.Run("failed save is a 500", func(t *testing.T) {
		env, _ := certEnv(t, false)
		env.store.failWrites = true
		rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("status %d", rr.Code)
		}
	})

	t.Run("feature off is 404, directory account is 403", func(t *testing.T) {
		env, _ := certEnv(t, false)
		env.security.SetClientCertPool(nil)
		if rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert); rr.Code != http.StatusNotFound {
			t.Fatalf("off: status %d", rr.Code)
		}
		env.security.SetClientCertPool(ca.pool)
		p := env.store.profile(t)
		p.AuthSource = auth.AuthSourceLDAP
		env.store.put(t, p)
		env.security.SetPasswordVerifier(allowAll{})
		if rr := certPost(env, "/settings/security/client-certs", url.Values{"password": {"right"}}, &good, env.security.AddClientCert); rr.Code != http.StatusForbidden {
			t.Fatalf("directory: status %d", rr.Code)
		}
		if env.store.writes != 0 {
			t.Fatal("wrote a directory account")
		}
	})
}

type allowAll struct{}

func (allowAll) VerifyAccountPassword(*bongov1.UserProfile, string) bool { return true }

func TestRemoveClientCertEndsSessions(t *testing.T) {
	ca := sharedCA(t)
	env, _ := certEnv(t, false)
	a, b := ca.issue(t, leafOpts{}), ca.issue(t, leafOpts{})
	p := env.store.profile(t)
	p.SessionGeneration = 2
	p.ClientCertificates = []*bongov1.ClientCertificate{
		{Sha256: certFingerprint(leafOf(t, a))}, {Sha256: certFingerprint(leafOf(t, b))},
	}
	env.store.put(t, p)
	epochOf := func(p *bongov1.UserProfile) string {
		return security.SessionEpoch(p.PasswordHash, p.TotpSecret, p.TotpEnabled, p.SessionGeneration)
	}
	oldEpoch := epochOf(p)
	this := middleware.CreateSessionCookie(throttleSessionSecret, reauthUserID, reauthEmail, false, false, false, oldEpoch)
	other := middleware.CreateSessionCookie(throttleSessionSecret, reauthUserID, reauthEmail, false, false, false, oldEpoch)

	fpHex := func(c tls.Certificate) string { return bytesToHex(certFingerprint(leafOf(t, c))) }
	do := func(pw, fp string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/settings/security/client-certs/remove", strings.NewReader(url.Values{"password": {pw}, "fingerprint": {fp}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = throttleTestIP
		req.AddCookie(this)
		req = req.WithContext(middleware.WithUserContext(req.Context(), reauthUserID, reauthEmail))
		rr := httptest.NewRecorder()
		env.security.RemoveClientCert(rr, req)
		return rr
	}

	if do("wrong", fpHex(a)); len(env.store.profile(t).ClientCertificates) != 2 {
		t.Fatal("removed without re-authentication")
	}
	if rr := do("right", "zz"); !strings.Contains(rr.Header().Get("Location"), "client-cert-not-found") {
		t.Fatalf("bad fingerprint: %q", rr.Header().Get("Location"))
	}
	rr := do("right", fpHex(a))
	after := env.store.profile(t)
	if len(after.ClientCertificates) != 1 || after.SessionGeneration != 3 {
		t.Fatalf("certs %d generation %d", len(after.ClientCertificates), after.SessionGeneration)
	}
	var reissued *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == "bongo_session" && c.Value != "" {
			reissued = c
		}
	}
	if reissued == nil {
		t.Fatal("caller's cookie not re-issued")
	}
	state := func(string) middleware.LiveSessionState {
		return middleware.LiveSessionState{Found: true, Epoch: epochOf(env.store.profile(t))}
	}
	protected := middleware.RequireAuth(throttleSessionSecret, state)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	code := func(c *http.Cookie) int {
		r := httptest.NewRequest(http.MethodGet, "/mail/INBOX", nil)
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		w := httptest.NewRecorder()
		protected.ServeHTTP(w, r)
		return w.Code
	}
	if code(reissued) != http.StatusOK {
		t.Error("re-issued cookie refused")
	}
	if code(other) != http.StatusSeeOther || code(this) != http.StatusSeeOther {
		t.Error("an old cookie still works after removal")
	}

	env.store.failWrites = true
	if rr := do("right", fpHex(b)); rr.Code != http.StatusInternalServerError {
		t.Fatalf("failed save: status %d", rr.Code)
	}
}

func bytesToHex(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, v := range b {
		out = append(out, digits[v>>4], digits[v&15])
	}
	return string(out)
}

// --- handshake ---

// With the agent-style config an expired or foreign certificate must not break
// the handshake: the request reaches the handler, which refuses the
// certificate. tls.VerifyClientCertIfGiven would abort the connection instead.
func TestClientCertHandshakeNeverRefusesBrowsers(t *testing.T) {
	ca := sharedCA(t)
	foreignCA := newTestCA(t)
	type result struct {
		peers int
		valid bool
	}
	tests := []struct {
		name  string
		cert  *tls.Certificate
		peers int
		valid bool
	}{
		{"none", nil, 0, false},
		{"valid", ptr(ca.issue(t, leafOpts{})), 1, true},
		{"expired", ptr(ca.issue(t, leafOpts{expired: true})), 1, false},
		{"other CA", ptr(foreignCA.issue(t, leafOpts{})), 1, false},
		{"server usage only", ptr(ca.issue(t, leafOpts{eku: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})), 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := make(chan result, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, ok := verifyClientCert(r, ca.pool)
				got <- result{len(r.TLS.PeerCertificates), ok}
				_, _ = io.WriteString(w, "ok")
			}))
			srv.EnableHTTP2 = true
			srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
			ApplyClientCertTLS(srv.TLS, ca.pool)
			srv.StartTLS()
			defer srv.Close()

			client := srv.Client()
			tr := client.Transport.(*http.Transport)
			tr.TLSClientConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				if tt.cert == nil {
					return &tls.Certificate{}, nil
				}
				return tt.cert, nil
			}
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Fatalf("handshake refused: %v", err)
			}
			_ = resp.Body.Close()
			r := <-got
			if r.peers != tt.peers || r.valid != tt.valid {
				t.Errorf("peers %d valid %v, want %d %v", r.peers, r.valid, tt.peers, tt.valid)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }
