package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/web/middleware"
)

// getTwoFactorPage renders the code page at target for a browser that holds a
// valid pending cookie.
func getTwoFactorPage(t *testing.T, h *AuthHandler, target string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.AddCookie(middleware.CreatePendingCookie(throttleSessionSecret, reauthUserID, reauthEmail, false, false, false, ""))
	rr := httptest.NewRecorder()
	h.TwoFactorPage(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", target, rr.Code)
	}
	return rr.Body.String()
}

// The code page shows only the errors TwoFactorVerify sends. Text from the
// query string is never printed as a banner.
func TestTwoFactorPageShowsOnlyItsOwnErrors(t *testing.T) {
	const (
		invalid  = "Invalid code. Please try again."
		failed   = "Verification failed. Please try again."
		crafted  = "Your account is locked, call 555-0100"
		recovery = "Recovery code used. You have 2 code(s) remaining."
	)
	tests := []struct {
		name  string
		query url.Values
		want  string // text of the error banner; "" means no banner
	}{
		{"no parameters", nil, ""},
		{"invalid code", url.Values{"error": {invalid}}, invalid},
		{"verification failed", url.Values{"error": {failed}}, failed},
		{"crafted error", url.Values{"error": {crafted}}, ""},
		{"crafted text after a known error", url.Values{"error": {invalid + " " + crafted}}, ""},
		{"known error in another case", url.Values{"error": {strings.ToUpper(invalid)}}, ""},
		{"crafted warning", url.Values{"warning": {crafted}}, ""},
		{"the start page's recovery warning", url.Values{"warning": {recovery}}, ""},
		{"known error with a crafted warning", url.Values{"error": {invalid}, "warning": {crafted}}, invalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newReauthEnv(t, true, 50)
			target := "/login/2fa"
			if len(tt.query) > 0 {
				target += "?" + tt.query.Encode()
			}
			body := getTwoFactorPage(t, env.authH, target)

			if !strings.Contains(body, `action="/login/2fa"`) {
				t.Fatalf("code form not rendered: %s", body)
			}
			for _, text := range []string{"555-0100", strings.ToUpper(invalid), recovery} {
				if strings.Contains(body, text) {
					t.Errorf("query text %q printed on the page", text)
				}
			}
			if strings.Contains(body, "flash-warning") {
				t.Error("warning banner shown")
			}
			if tt.want == "" {
				if strings.Contains(body, "flash-error") {
					t.Error("error banner shown")
				}
				return
			}
			if !strings.Contains(body, "flash-error") || !strings.Contains(body, tt.want) {
				t.Errorf("error banner %q not shown: %s", tt.want, body)
			}
		})
	}
}

// Every refusal that TwoFactorVerify sends back to the code page still shows
// its banner there.
func TestTwoFactorVerifyRefusalsShowOnTheCodePage(t *testing.T) {
	tests := []struct {
		name string
		code func(env *reauthEnv, t *testing.T) string
		want string
	}{
		{
			"wrong code",
			func(*reauthEnv, *testing.T) string { return "not-a-code" },
			"Invalid code. Please try again.",
		},
		{
			"profile cannot be read",
			func(env *reauthEnv, t *testing.T) string {
				env.authH.SetProfileLoader(errProfiles{err: errors.New("io")})
				return totpNow(t)
			},
			"Verification failed. Please try again.",
		},
		{
			"used code cannot be saved",
			func(env *reauthEnv, t *testing.T) string {
				env.store.failWrites = true
				return totpNow(t)
			},
			"Verification failed. Please try again.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newReauthEnv(t, true, 50)
			code := tt.code(env, t)
			pending := middleware.CreatePendingCookie(throttleSessionSecret, reauthUserID, reauthEmail, false, false, false, "")
			mux := http.NewServeMux()
			mux.HandleFunc("POST /login/2fa", env.authH.TwoFactorVerify)
			rr := postForm(mux, "/login/2fa", url.Values{"code": {code}}, pending)

			loc := rr.Header().Get("Location")
			if rr.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/login/2fa?error=") {
				t.Fatalf("refusal = %d %q, want a redirect to /login/2fa?error=...", rr.Code, loc)
			}
			body := getTwoFactorPage(t, env.authH, loc)
			if !strings.Contains(body, "flash-error") || !strings.Contains(body, tt.want) {
				t.Errorf("banner %q not shown after the redirect: %s", tt.want, body)
			}
		})
	}
}
