package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func post2FA(env *reauthEnv, ip, code string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.Handle("POST /login/2fa", env.limiter.LoginRateLimit()(http.HandlerFunc(env.authH.TwoFactorVerify)))
	req := httptest.NewRequest(http.MethodPost, "/login/2fa", strings.NewReader(url.Values{"code": {code}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = ip + ":1"
	req.AddCookie(middleware.CreatePendingCookie(throttleSessionSecret, reauthUserID, reauthEmail, false, false, false, ""))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

// Whoever has the password gets a fixed number of wrong codes, from however
// many addresses they come.
func TestSecondFactorLimitPerAccount(t *testing.T) {
	env := newReauthEnv(t, true, 5)
	for i := range secondFactorMaxWrong {
		if rr := post2FA(env, fmt.Sprintf("198.51.100.%d", i+1), "000000"); rr.Code != http.StatusSeeOther {
			t.Fatalf("wrong code %d = %d, want 303", i+1, rr.Code)
		}
	}
	for name, code := range map[string]string{"totp": totpNow(t), "recovery": env.recovery[0]} {
		if rr := post2FA(env, "198.51.100.200", code); rr.Code != http.StatusTooManyRequests {
			t.Errorf("%s code on a blocked account = %d, want 429", name, rr.Code)
		}
	}
	if env.store.writes != 0 {
		t.Error("a refused code was consumed")
	}
}

func TestSecondFactorSuccessClearsWrongCodes(t *testing.T) {
	env := newReauthEnv(t, true, 5)
	for i := range secondFactorMaxWrong - 1 {
		post2FA(env, fmt.Sprintf("198.51.100.%d", i+1), "000000")
	}
	if rr := post2FA(env, "198.51.100.200", totpNow(t)); rr.Header().Get("Location") == "" || strings.Contains(rr.Header().Get("Location"), "error") {
		t.Fatalf("right code refused: %d %q", rr.Code, rr.Header().Get("Location"))
	}
	for i := range 3 {
		if rr := post2FA(env, "198.51.100.201", "000000"); rr.Code != http.StatusSeeOther {
			t.Fatalf("wrong code %d after a success = %d, want 303", i+1, rr.Code)
		}
	}
}

type slowWebRefusal struct{ checks atomic.Int32 }

func (a *slowWebRefusal) Authenticate(string, string) (string, error) {
	a.checks.Add(1)
	time.Sleep(20 * time.Millisecond)
	return "", auth.ErrBadCredentials
}

// Sign-in requests that arrive at the same moment share one budget of guesses.
func TestLoginParallelGuessesShareTheBudget(t *testing.T) {
	const max = 5
	a := &slowWebRefusal{}
	h := NewAuthHandler(a, throttleSessionSecret)
	rl := middleware.NewLoginRateLimiter(max, time.Minute)
	h.SetRateLimiter(rl)
	login := rl.LoginRateLimit()(http.HandlerFunc(h.Login))
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() { postForm(login, "/login", loginForm("victim@example.com", "guess")) })
	}
	wg.Wait()
	if n := a.checks.Load(); n != max {
		t.Fatalf("%d passwords checked, want %d", n, max)
	}
}

type busyPasswords struct{}

func (busyPasswords) VerifyAccountPassword(*bongov1.UserProfile, string) error { return auth.ErrBusy }

// A busy node has not judged the password: 503, and no failure is counted.
func TestReauthBusyIsNotAFailure(t *testing.T) {
	env := newReauthEnv(t, false, 1)
	env.security.SetPasswordVerifier(busyPasswords{})
	if rr := env.call(reauthEndpoints[0], "right", ""); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d, want 503", rr.Code)
	}
	if env.limiter.IsLimited("203.0.113.50") || env.store.writes != 0 {
		t.Error("a busy answer was counted or wrote the profile")
	}
}
