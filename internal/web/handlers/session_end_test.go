package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func (env *reauthEnv) post(fn http.HandlerFunc, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = throttleTestIP
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req = req.WithContext(middleware.WithUserContext(req.Context(), reauthUserID, reauthEmail))
	rr := httptest.NewRecorder()
	fn(rr, req)
	return rr
}

func setupCookieOf(rr *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rr.Result().Cookies() {
		if c.Name == totpPendingCookieName && c.Value != "" {
			return c
		}
	}
	return nil
}

func setupCode(t *testing.T, at time.Time) string {
	t.Helper()
	code, err := totp.GenerateCode(attackerSecretB32, at)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestSetupTOTPNeedsThePassword(t *testing.T) {
	for password, want := range map[string]bool{"": false, "wrong": false, "right": true} {
		env := newReauthEnv(t, false, 50)
		rr := env.post(env.security.SetupTOTP, url.Values{"password": {password}})
		if got := setupCookieOf(rr) != nil; got != want {
			t.Errorf("password %q: setup started = %v, want %v (status %d)", password, got, want, rr.Code)
		}
	}
}

// A setup cookie is good for the account and the credentials it was made for.
func TestConfirmTOTPRefusesAnotherSetup(t *testing.T) {
	for name, prepare := range map[string]func(env *reauthEnv, rr *httptest.ResponseRecorder){
		"another user": func(env *reauthEnv, rr *httptest.ResponseRecorder) {
			env.security.setTOTPPendingCookie(rr, attackerSecretB32, "u-mallory", profileEpoch(env.store.profile(t)))
		},
		"credentials changed since": func(env *reauthEnv, rr *httptest.ResponseRecorder) {
			p := env.store.profile(t)
			env.security.setTOTPPendingCookie(rr, attackerSecretB32, reauthUserID, profileEpoch(p))
			p.SessionGeneration++
			env.store.put(t, p)
		},
	} {
		env := newReauthEnv(t, false, 50)
		rr := httptest.NewRecorder()
		prepare(env, rr)
		if got := confirmTOTP(env, setupCode(t, time.Now()), setupCookieOf(rr)); got.Code != http.StatusSeeOther {
			t.Errorf("%s: status = %d, want a redirect", name, got.Code)
		}
		if env.store.profile(t).TotpEnabled {
			t.Errorf("%s: the second factor was enrolled", name)
		}
	}
}

// Turning 2FA on and off again must not bring back an earlier session epoch.
func TestSessionEpochNeverComesBack(t *testing.T) {
	env := newReauthEnv(t, false, 50)
	setup := pendingSetupCookie(t, env, attackerSecretB32)
	seen := []string{profileEpoch(env.store.profile(t))}
	step := func(name string) {
		t.Helper()
		epoch := profileEpoch(env.store.profile(t))
		if slices.Contains(seen, epoch) {
			t.Errorf("%s: the epoch of an earlier state is back", name)
		}
		seen = append(seen, epoch)
	}
	if rr := confirmTOTP(env, setupCode(t, time.Now()), setup); rr.Code != http.StatusOK {
		t.Fatalf("enrol: %d", rr.Code)
	}
	step("on")
	if env.store.profile(t).SessionGeneration == 0 {
		t.Error("enrolment did not bump the session generation")
	}
	env.post(env.security.DisableTOTP, url.Values{"password": {"right"}, "totp_code": {setupCode(t, time.Now().Add(30*time.Second))}})
	if env.store.profile(t).TotpEnabled {
		t.Fatal("2FA still on")
	}
	step("off")
	confirmTOTP(env, setupCode(t, time.Now()), setup)
	if env.store.profile(t).TotpEnabled {
		t.Error("the setup cookie of the first enrolment worked again")
	}
}

func TestStreamEndsWithTheSession(t *testing.T) {
	defer func(d time.Duration) { sessionCheckInterval = d }(sessionCheckInterval)
	sessionCheckInterval = 5 * time.Millisecond

	secret := []byte("test-secret-key-32-bytes-long!!")
	good := middleware.LiveSessionState{Found: true, Epoch: "e1", IsAdmin: true}
	user := middleware.LiveSessionState{Found: true, Epoch: "e1"}
	with := func(change func(*middleware.LiveSessionState)) middleware.LiveSessionState {
		st := good
		change(&st)
		return st
	}
	for _, tt := range []struct {
		name         string
		first, later middleware.LiveSessionState
		wantEnd      bool
	}{
		{"unchanged", good, good, false},
		{"user, unchanged", user, user, false},
		{"user, state unreadable", user, middleware.LiveSessionState{}, false},
		{"user, credentials changed", user, middleware.LiveSessionState{Found: true, Epoch: "e2"}, true},
		{"user, deleted", user, middleware.LiveSessionState{Missing: true}, true},
		{"credentials changed", good, with(func(s *middleware.LiveSessionState) { s.Epoch = "e2" }), true},
		{"disabled", good, with(func(s *middleware.LiveSessionState) { s.Disabled = true }), true},
		{"deleted", good, middleware.LiveSessionState{Missing: true}, true},
		{"no longer admin", good, with(func(s *middleware.LiveSessionState) { s.IsAdmin = false }), true},
		{"admin right unknown", good, with(func(s *middleware.LiveSessionState) { s.AdminUnknown = true }), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			state := func(string) middleware.LiveSessionState {
				if calls++; calls == 1 {
					return tt.first
				}
				return tt.later
			}
			h := middleware.RequireAuth(secret, state)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				ctx, cancel := streamContext(r)
				defer cancel()
				wait := 10 * time.Second
				if !tt.wantEnd {
					wait = 100 * time.Millisecond
				}
				ended := false
				select {
				case <-ctx.Done():
					ended = true
				case <-time.After(wait):
				}
				if ended != tt.wantEnd {
					t.Errorf("stream ended = %v, want %v", ended, tt.wantEnd)
				}
			}))
			r := httptest.NewRequest(http.MethodGet, "/events", nil)
			r.AddCookie(middleware.CreateSessionCookie(secret, "u1", "a@x", false, true, false, "e1"))
			h.ServeHTTP(httptest.NewRecorder(), r)
		})
	}
}

// A request that read the profile before the account was deleted, and saves it
// afterwards, must not bring the account back.
func TestDeleteUserIsNotUndoneByALateProfileWrite(t *testing.T) {
	h, applier, _ := newAdminDeleteTestHandler(t)
	raw, err := proto.Marshal(&bongov1.UserProfile{Email: "late@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("/user/u-late/profile")
	if err := applier.ps.Set(key, raw); err != nil {
		t.Fatal(err)
	}

	unlock := lockUser("u-late") // the late request, between its read and its write
	done := make(chan struct{})
	go func() {
		defer close(done)
		deleteUserRequest(t, h, "u-late", "u-admin")
	}()
	select {
	case <-done:
		t.Error("the delete did not wait for the running profile change")
	case <-time.After(200 * time.Millisecond):
	}
	if err := applier.ps.Set(key, raw); err != nil {
		t.Fatal(err)
	}
	unlock()
	<-done
	if _, err := applier.ps.Get(key); err == nil {
		t.Error("the profile is back")
	}
}

// A profile that cannot be deleted fails the request with nothing deleted.
func TestDeleteUserStopsWhenTheProfileStays(t *testing.T) {
	h, applier, _ := newAdminDeleteTestHandler(t)
	raw, err := proto.Marshal(&bongov1.UserProfile{Email: "stays@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"profile", "mail/m1", "preferences"} {
		if err := applier.ps.Set([]byte("/user/u-stays/"+key), raw); err != nil {
			t.Fatal(err)
		}
	}
	h.applier = refuseKeyApplier{applier, "/user/u-stays/profile"}
	if w := deleteUserRequest(t, h, "u-stays", "u-admin"); w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", w.Code)
	}
	for _, key := range []string{"mail/m1", "preferences"} {
		if _, err := applier.ps.Get([]byte("/user/u-stays/" + key)); err != nil {
			t.Errorf("%s: %v, want it kept", key, err)
		}
	}
}

type refuseKeyApplier struct {
	*directApplierTags
	key string
}

func (a refuseKeyApplier) ApplyCommand(cmd *bongov1.RaftCommand, d time.Duration) error {
	if string(cmd.Key) == a.key {
		return errors.New("raft unavailable")
	}
	return a.directApplierTags.ApplyCommand(cmd, d)
}
