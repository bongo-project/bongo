package handlers

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// countVerifier swaps the checkClientCert seam for one that counts calls.
// Not t.Parallel: it replaces a package-level variable.
func countVerifier(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	orig := checkClientCert
	checkClientCert = func(r *http.Request, pool *x509.CertPool) (*x509.Certificate, bool) {
		n.Add(1)
		return orig(r, pool)
	}
	t.Cleanup(func() { checkClientCert = orig })
	return &n
}

// The chain verify is the expensive step of a certificate login. It must run
// exactly once on every path, whatever the account lookup finds, so response
// time does not tell an unknown address from a live one.
func TestCertificateLoginVerifiesOnEveryPath(t *testing.T) {
	ca := sharedCA(t)
	good := ca.issue(t, leafOpts{})
	unregistered := ca.issue(t, leafOpts{cn: "mallory"})
	profile := func(mod func(p *bongov1.UserProfile)) *bongov1.UserProfile {
		p := &bongov1.UserProfile{Email: "alice@example.com", ClientCertificates: []*bongov1.ClientCertificate{
			{Sha256: certFingerprint(leafOf(t, good))},
		}}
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
		ok      bool
	}{
		{name: "unknown account", email: "nobody@example.com", profile: profile(nil), cert: &good},
		{name: "unknown account without certificate", email: "nobody@example.com", profile: profile(nil)},
		{name: "disabled", email: "alice@example.com", profile: profile(func(p *bongov1.UserProfile) { p.Disabled = true }), cert: &good},
		{name: "resource", email: "alice@example.com", profile: profile(func(p *bongov1.UserProfile) { p.Kind = "resource" }), cert: &good},
		{name: "web switched off", email: "alice@example.com", profile: profile(func(p *bongov1.UserProfile) { p.DisabledFeatures = []string{store.FeatureWeb} }), cert: &good},
		{name: "directory", email: "alice@example.com", profile: profile(func(p *bongov1.UserProfile) { p.AuthSource = auth.AuthSourceLDAP }), cert: &good},
		{name: "live, unregistered certificate", email: "alice@example.com", profile: profile(nil), cert: &unregistered},
		{name: "live, no certificate", email: "alice@example.com", profile: profile(nil)},
		{name: "live, success", email: "alice@example.com", profile: profile(nil), cert: &good, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := countVerifier(t)
			ath := &certAuth{
				users:    map[string]string{"alice@example.com": "u-alice"},
				profiles: map[string]*bongov1.UserProfile{"u-alice": tt.profile},
			}
			h := NewAuthHandler(ath, throttleSessionSecret)
			h.SetRateLimiter(&recordingLimiter{})
			h.SetClientCertPool(ca.pool)

			form := url.Values{"email": {tt.email}}
			req := httptest.NewRequest(http.MethodPost, "/login/certificate", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.RemoteAddr = throttleTestIP
			req = withPeer(req, tt.cert)
			rr := httptest.NewRecorder()
			h.CertificateLogin(rr, req)

			if got := calls.Load(); got != 1 {
				t.Errorf("verifier calls = %d, want 1", got)
			}
			if success := rr.Code == http.StatusSeeOther; success != tt.ok {
				t.Errorf("status %d, want success %v", rr.Code, tt.ok)
			}
		})
	}
}

func twoCerts() []*bongov1.ClientCertificate {
	return []*bongov1.ClientCertificate{
		{Sha256: bytes.Repeat([]byte{1}, 32), Subject: "one"},
		{Sha256: bytes.Repeat([]byte{2}, 32), Subject: "two"},
	}
}

// A password change removes every registered certificate in the profile
// write that bumps the epoch, and says so; a refused change keeps them.
func TestChangePasswordClearsClientCerts(t *testing.T) {
	ep := reauthEndpoints[0]
	change := func(env *reauthEnv, pw string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/settings/security", nil)
		req.PostForm = ep.form(pw, "")
		req.Form = req.PostForm
		req.RemoteAddr = throttleTestIP
		req = req.WithContext(middleware.WithUserContext(req.Context(), reauthUserID, reauthEmail))
		rr := httptest.NewRecorder()
		env.security.ChangePassword(rr, req)
		return rr
	}

	t.Run("registered", func(t *testing.T) {
		env := newReauthEnv(t, false, 50)
		p := env.store.profile(t)
		p.SessionGeneration = 7
		p.ClientCertificates = twoCerts()
		env.store.put(t, p)

		if change(env, "wrong"); len(env.store.profile(t).ClientCertificates) != 2 {
			t.Fatal("a refused change removed certificates")
		}
		rr := change(env, "right")
		after := env.store.profile(t)
		if len(after.ClientCertificates) != 0 {
			t.Errorf("%d certificates left after a password change", len(after.ClientCertificates))
		}
		if after.SessionGeneration != 8 {
			t.Errorf("SessionGeneration = %d, want 8 (same write)", after.SessionGeneration)
		}
		loc := rr.Header().Get("Location")
		if !strings.Contains(loc, "flash="+flashSecurityPasswordChanged.id) || !strings.Contains(loc, "flash="+flashSecurityClientCertsCleared.id) {
			t.Errorf("location %q does not tell the user", loc)
		}
	})
	t.Run("none registered", func(t *testing.T) {
		env := newReauthEnv(t, false, 50)
		rr := change(env, "right")
		if loc := rr.Header().Get("Location"); strings.Contains(loc, flashSecurityClientCertsCleared.id) {
			t.Errorf("location %q reports certificates that never existed", loc)
		}
	})
}

// An admin password reset removes every registered certificate in the same
// write and tells the admin next to the temporary password.
func TestResetPasswordClearsClientCerts(t *testing.T) {
	const notice = "registered client certificates were removed too"
	for _, withCerts := range []bool{true, false} {
		name := "registered"
		if !withCerts {
			name = "none registered"
		}
		t.Run(name, func(t *testing.T) {
			const userID = "u-certs"
			h, _, _, applier := newQuotaTestEnv(t)
			old, _ := bcrypt.GenerateFromPassword([]byte("old"), bcrypt.MinCost)
			p := &bongov1.UserProfile{Email: "c@example.com", PasswordHash: old, SessionGeneration: 2}
			if withCerts {
				p.ClientCertificates = twoCerts()
			}
			putStoredProfile(t, applier, userID, p)

			w := httptest.NewRecorder()
			h.ResetPassword(w, resetRequest(userID))
			if w.Code != http.StatusOK {
				t.Fatalf("status %d", w.Code)
			}
			after := readStoredProfile(t, h, userID)
			if len(after.ClientCertificates) != 0 || after.SessionGeneration != 3 {
				t.Errorf("certificates %d generation %d", len(after.ClientCertificates), after.SessionGeneration)
			}
			if got := strings.Contains(w.Body.String(), notice); got != withCerts {
				t.Errorf("notice shown = %v, want %v", got, withCerts)
			}
		})
	}
}

// An admin 2FA reset removes every registered certificate and says so; the
// control-listener reset does the same.
func TestTwoFactorResetClearsClientCerts(t *testing.T) {
	t.Run("admin", func(t *testing.T) {
		e := newAdminScopeTestEnv(t)
		p := enable2FA(t, e.ps, e.applier, e.d1UserID)
		p.ClientCertificates = twoCerts()
		saveTestProfile(t, e.applier, e.d1UserID, p)

		w := e.reset2FA(t, e.d1UserID, false)
		loc := w.Header().Get("Location")
		if w.Code != http.StatusSeeOther || !strings.Contains(loc, "flash="+flashTwoFactorReset.id) || !strings.Contains(loc, "flash="+flashTwoFactorResetClientCerts.id) {
			t.Fatalf("status %d location %q", w.Code, loc)
		}
		after := loadTestProfile(t, e.ps, e.d1UserID)
		assertCleared(t, p, after)
		if len(after.ClientCertificates) != 0 {
			t.Errorf("%d certificates left after a 2FA reset", len(after.ClientCertificates))
		}
	})
	t.Run("admin, none registered", func(t *testing.T) {
		e := newAdminScopeTestEnv(t)
		enable2FA(t, e.ps, e.applier, e.d1UserID)
		w := e.reset2FA(t, e.d1UserID, false)
		if loc := w.Header().Get("Location"); strings.Contains(loc, flashTwoFactorResetClientCerts.id) {
			t.Errorf("location %q reports certificates that never existed", loc)
		}
	})
	t.Run("control listener", func(t *testing.T) {
		e := newAdminScopeTestEnv(t)
		p := enable2FA(t, e.ps, e.applier, e.d1UserID)
		p.ClientCertificates = twoCerts()
		saveTestProfile(t, e.applier, e.d1UserID, p)

		h := NewTwoFactorResetHandler(e.ps, e.applier, discardLogger())
		w := httptest.NewRecorder()
		h.Reset(w, httptest.NewRequest(http.MethodPost, "/internal/user/reset-2fa", strings.NewReader(`{"email":"user1@`+testDomain1+`"}`)))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		if n := len(loadTestProfile(t, e.ps, e.d1UserID).ClientCertificates); n != 0 {
			t.Errorf("%d certificates left after a control reset", n)
		}
	})
}
