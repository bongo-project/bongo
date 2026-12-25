package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/bongo-project/bongo/internal/security"
)

type contextKey string

const (
	userIDKey           contextKey = "userID"
	emailKey            contextKey = "email"
	adminKey            contextKey = "isAdmin"
	stateUnavailableKey contextKey = "sessionStateUnavailable"
	disabledFeaturesKey contextKey = "disabledFeatures"
	sessionValidKey     contextKey = "sessionValid"

	cookieName        = "bongo_session"
	pendingCookieName = "bongo_2fa_pending"
	pendingCookieTTL  = 5 * time.Minute

	// Each signed cookie type derives its own subkey from the raw session
	// secret. Their JSON payloads overlap (uid, email, exp...), so sharing a
	// key would make one type decode as another. The session purpose must not
	// change: doing so would log every user out.
	sessionCookiePurpose = "bongo/session-cookie/v1"
	pendingCookiePurpose = "bongo/2fa-pending-cookie/v1"

	// TOTPSetupCookiePurpose is the subkey purpose for the TOTP-setup cookie.
	TOTPSetupCookiePurpose = "bongo/totp-setup-cookie/v1"
)

// PendingData represents the signed 2FA-pending cookie payload.
type PendingData struct {
	UserID   string `json:"uid"`
	Email    string `json:"email"`
	Remember bool   `json:"rem,omitempty"`
	IsAdmin  bool   `json:"adm,omitempty"`
	Exp      int64  `json:"exp"`
	// Epoch is the account's credential fingerprint (security.SessionEpoch)
	// when the password step passed. The 2FA step refuses the cookie if the
	// account has changed since, so a password reset ends a login in flight.
	// Empty for cookies issued before this field existed (not checked).
	Epoch string `json:"ep,omitempty"`
}

// SessionData represents the signed session cookie payload.
type SessionData struct {
	UserID  string `json:"uid"`
	Email   string `json:"email"`
	Exp     int64  `json:"exp"`
	IsAdmin bool   `json:"adm,omitempty"`
	// Epoch is a fingerprint of the user's credential state at login (see
	// security.SessionEpoch). RequireAuth revokes the session if it no longer
	// matches the account's current state, so a password change or 2FA toggle
	// invalidates outstanding sessions. Empty for cookies issued before this
	// field existed (those are simply not epoch-checked).
	Epoch string `json:"ep,omitempty"`
}

// LiveSessionState is the account state re-checked on every request. Because the
// session cookie is self-contained, this is where disable/admin/credential
// changes are re-evaluated so they take effect immediately rather than at the
// next login or expiry.
type LiveSessionState struct {
	// Found is false when the profile could not be read; with Missing also
	// false that means a store error. The session stays usable but carries no
	// admin rights (RequireAuth ignores the cookie's admin snapshot).
	Found bool
	// Missing means the account no longer exists (profile not found): revoke.
	// A separate field so the zero value means "store error", not "deleted".
	Missing bool
	// AdminUnknown means the profile was read but whether the account is an
	// admin could not be settled (the directory did not answer). IsAdmin is
	// then false and admin gates answer 503; Disabled, Epoch and
	// DisabledFeatures are known and bind as always.
	AdminUnknown bool
	Disabled     bool
	IsAdmin      bool
	Epoch        string
	// DisabledFeatures are the switches an admin turned off for the account
	// (store.Feature*), carried into the request context so a gated route
	// needs no second profile read.
	DisabledFeatures []string
}

// CreateSessionCookie creates a signed session cookie.
// Set secure to true when the server is running over HTTPS to enable the Secure flag.
// epoch is the credential fingerprint (security.SessionEpoch) used for live
// revocation; pass "" to opt out.
func CreateSessionCookie(secret []byte, userID, email string, remember, isAdmin, secure bool, epoch string) *http.Cookie {
	expiry := 24 * time.Hour
	if remember {
		expiry = 30 * 24 * time.Hour
	}

	data := SessionData{
		UserID:  userID,
		Email:   email,
		Exp:     time.Now().Add(expiry).Unix(),
		IsAdmin: isAdmin,
		Epoch:   epoch,
	}

	payload, _ := json.Marshal(data)
	value := SignValue(secret, sessionCookiePurpose, payload)

	return &http.Cookie{ // #nosec G124 -- Secure is set from runtime TLS/proxy config so dev HTTP can still log in
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(expiry.Seconds()),
	}
}

// ReissueSessionCookie re-signs an existing session with a new epoch while
// keeping its original expiry, so a credential change keeps the calling device
// signed in without extending the session lifetime. The caller must have
// obtained data from ParseSessionCookie (so Exp is in the future).
func ReissueSessionCookie(secret []byte, data SessionData, secure bool, epoch string) *http.Cookie {
	data.Epoch = epoch
	payload, _ := json.Marshal(data)
	maxAge := int(data.Exp - time.Now().Unix())
	if maxAge < 1 {
		maxAge = 1
	}
	return &http.Cookie{ // #nosec G124 -- Secure is set from runtime TLS/proxy config so dev HTTP can still log in
		Name:     cookieName,
		Value:    SignValue(secret, sessionCookiePurpose, payload),
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	}
}

// ClearSessionCookie returns a cookie that clears the session.
func ClearSessionCookie() *http.Cookie {
	return &http.Cookie{ // #nosec G124 -- clearing must also work for non-Secure dev cookies
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	}
}

// RequireAuth is middleware that validates the session cookie and injects
// userID and email into the request context. Redirects to /login on failure.
// For HTMX requests it uses HX-Redirect so the browser does a full-page
// navigation instead of swapping the login page into a partial target.
// stateFn, when non-nil, is consulted on every request so that disabling a
// user, changing their password, toggling 2FA, or changing their admin status
// takes effect immediately despite the self-contained cookie. It is the only
// place live account state is re-checked. Missing=true (account deleted)
// revokes the session. Found=false && !Missing (store error) keeps the session
// readable but drops admin rights: isAdmin is false whatever the cookie says,
// and admin gates answer 503 (see SessionStateUnavailable). A nil stateFn
// (tests only) trusts the cookie snapshot.
func RequireAuth(secret []byte, stateFn func(userID string) LiveSessionState) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cookie, err := r.Cookie(cookieName)
			if err != nil {
				redirectToLogin(w, r)
				return
			}

			data, err := validateCookie(secret, cookie.Value)
			if err != nil {
				redirectToLogin(w, r)
				return
			}

			if data.UserID == "" || time.Now().Unix() > data.Exp {
				redirectToLogin(w, r)
				return
			}

			// Re-evaluate live account state. With no stateFn the cookie
			// snapshot stands; otherwise the live value always wins, and a
			// store error means no admin rights.
			isAdmin := data.IsAdmin
			stateUnavailable := false
			var disabledFeatures []string
			if stateFn != nil {
				st := stateFn(data.UserID)
				if st.Missing {
					http.SetCookie(w, ClearSessionCookie())
					redirectToLogin(w, r)
					return
				}
				if st.Found {
					if st.revokes(data) {
						http.SetCookie(w, ClearSessionCookie())
						redirectToLogin(w, r)
						return
					}
					isAdmin = st.IsAdmin && !st.AdminUnknown
					stateUnavailable = st.AdminUnknown
					disabledFeatures = st.DisabledFeatures
				} else {
					isAdmin = false
					stateUnavailable = true
				}
			}

			ctx := context.WithValue(r.Context(), userIDKey, data.UserID)
			ctx = context.WithValue(ctx, emailKey, data.Email)
			ctx = context.WithValue(ctx, adminKey, isAdmin)
			if stateUnavailable {
				ctx = context.WithValue(ctx, stateUnavailableKey, true)
			}
			ctx = context.WithValue(ctx, disabledFeaturesKey, disabledFeatures)
			ctx = context.WithValue(ctx, sessionValidKey, func() bool {
				return sessionStands(data, isAdmin, stateFn)
			})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// revokes reports whether the live state ends the session: the account is
// disabled, or its credentials changed since the session was issued.
func (st LiveSessionState) revokes(data *SessionData) bool {
	return st.Disabled || (data.Epoch != "" && st.Epoch != "" && data.Epoch != st.Epoch)
}

// sessionStands is RequireAuth's decision made again for a request that is
// still running. wasAdmin is what the request was admitted with: losing the
// admin right ends it too, because its handler checked that right once. A
// store error keeps an ordinary session, as in RequireAuth.
func sessionStands(data *SessionData, wasAdmin bool, stateFn func(userID string) LiveSessionState) bool {
	if time.Now().Unix() > data.Exp {
		return false
	}
	if stateFn == nil {
		return true
	}
	st := stateFn(data.UserID)
	if st.Missing || (st.Found && st.revokes(data)) {
		return false
	}
	return !wasAdmin || (st.Found && st.IsAdmin && !st.AdminUnknown)
}

// SessionStillValid reports whether the session that started this request is
// still good. A long-lived response must ask it regularly (see streamContext in
// the handlers). Without RequireAuth in the chain it is always true.
func SessionStillValid(ctx context.Context) bool {
	valid, ok := ctx.Value(sessionValidKey).(func() bool)
	return !ok || valid()
}

// redirectToLogin sends the client to /login. For HTMX requests it uses the
// HX-Redirect header so the browser performs a full-page navigation rather
// than swapping the login form into a partial target element.
func redirectToLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// RequireAdmin is middleware that checks the admin flag in the session.
// Must be used after RequireAuth. Returns 503 when the live account state could
// not be read (SessionStateUnavailable), otherwise 403 for non-admin users.
func RequireAdmin(secret []byte) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if SessionStateUnavailable(r.Context()) {
				http.Error(w, "account state unavailable", http.StatusServiceUnavailable)
				return
			}
			if !AdminFromContext(r.Context()) {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// SessionStateUnavailable reports whether RequireAuth could not read the live
// account state for this request (a store error).
func SessionStateUnavailable(ctx context.Context) bool {
	v, _ := ctx.Value(stateUnavailableKey).(bool)
	return v
}

// AdminFromContext returns whether the current user is an admin.
func AdminFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(adminKey).(bool)
	return v
}

// UserFromContext returns the userID and email from the request context.
func UserFromContext(ctx context.Context) (userID, email string) {
	if v, ok := ctx.Value(userIDKey).(string); ok {
		userID = v
	}
	if v, ok := ctx.Value(emailKey).(string); ok {
		email = v
	}
	return
}

// WithUserContext injects userID and email into a context for use in tests.
// Production code should use the RequireAuth middleware instead.
func WithUserContext(ctx context.Context, userID, email string) context.Context {
	ctx = context.WithValue(ctx, userIDKey, userID)
	ctx = context.WithValue(ctx, emailKey, email)
	return ctx
}

// WithAdminContext sets the global-admin flag in a context for use in tests.
// Production code should use the RequireAuth middleware instead.
func WithAdminContext(ctx context.Context, isAdmin bool) context.Context {
	return context.WithValue(ctx, adminKey, isAdmin)
}

// ParseSessionCookie returns the session data in r's cookie if it is validly
// signed and unexpired. It does not consult live account state; callers that
// act on the result (logout) must compare the epoch themselves.
func ParseSessionCookie(secret []byte, r *http.Request) (*SessionData, error) {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return nil, err
	}
	data, err := validateCookie(secret, cookie.Value)
	if err != nil {
		return nil, err
	}
	if data.UserID == "" || time.Now().Unix() > data.Exp {
		return nil, http.ErrNoCookie
	}
	return data, nil
}

func validateCookie(secret []byte, value string) (*SessionData, error) {
	payload, err := VerifyValue(secret, sessionCookiePurpose, value)
	if err != nil {
		return nil, err
	}
	var data SessionData
	if err := json.Unmarshal(payload, &data); err != nil {
		return nil, err
	}
	return &data, nil
}

// SignValue returns "payload.signature" for payload, signed with the subkey
// derived for purpose.
func SignValue(secret []byte, purpose string, payload []byte) string {
	return base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(sign(secret, purpose, payload))
}

// VerifyValue checks a SignValue string against the subkey for purpose and
// returns the payload. It is the single place cookie parsing and the purpose
// check happen.
func VerifyValue(secret []byte, purpose, value string) ([]byte, error) {
	var payloadB64, sigB64 string
	for i := len(value) - 1; i >= 0; i-- {
		if value[i] == '.' {
			payloadB64 = value[:i]
			sigB64 = value[i+1:]
			break
		}
	}
	if payloadB64 == "" || sigB64 == "" {
		return nil, http.ErrNoCookie
	}

	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, err
	}

	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, err
	}

	if !hmac.Equal(sig, sign(secret, purpose, payload)) {
		return nil, http.ErrNoCookie
	}
	return payload, nil
}

// CreatePendingCookie creates a short-lived signed cookie indicating that 2FA is required.
func CreatePendingCookie(secret []byte, userID, email string, remember, isAdmin, secure bool, epoch string) *http.Cookie {
	data := PendingData{
		UserID:   userID,
		Email:    email,
		Remember: remember,
		IsAdmin:  isAdmin,
		Exp:      time.Now().Add(pendingCookieTTL).Unix(),
		Epoch:    epoch,
	}

	payload, _ := json.Marshal(data)
	value := SignValue(secret, pendingCookiePurpose, payload)

	return &http.Cookie{ // #nosec G124 -- Secure is set from runtime TLS/proxy config so dev HTTP can still complete 2FA
		Name:     pendingCookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(pendingCookieTTL.Seconds()),
	}
}

// ValidatePendingCookie validates the 2FA-pending cookie and returns its payload.
// Returns an error if the cookie is missing, tampered with, or expired.
func ValidatePendingCookie(secret []byte, r *http.Request) (*PendingData, error) {
	cookie, err := r.Cookie(pendingCookieName)
	if err != nil {
		return nil, http.ErrNoCookie
	}

	payload, err := VerifyValue(secret, pendingCookiePurpose, cookie.Value)
	if err != nil {
		return nil, err
	}

	var data PendingData
	if err := json.Unmarshal(payload, &data); err != nil {
		return nil, err
	}

	if time.Now().Unix() > data.Exp {
		return nil, http.ErrNoCookie
	}

	return &data, nil
}

// ClearPendingCookie returns a cookie that clears the 2FA-pending cookie.
func ClearPendingCookie() *http.Cookie {
	return &http.Cookie{ // #nosec G124 -- clearing must also work for non-Secure dev 2FA cookies
		Name:     pendingCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	}
}

func sign(secret []byte, purpose string, payload []byte) []byte {
	mac := hmac.New(sha256.New, security.DeriveKey(secret, purpose))
	mac.Write(payload)
	return mac.Sum(nil)
}

// FeatureDisabled reports whether an admin switched feature off for the
// current user, as of this request's live account state.
func FeatureDisabled(ctx context.Context, feature string) bool {
	v, _ := ctx.Value(disabledFeaturesKey).([]string)
	return slices.Contains(v, feature)
}

// RequireFeature gates a route on a per-user feature switch. It answers 404
// when the feature is off for the user and 503 when the live account state
// could not be read (fail closed). Must be used after RequireAuth.
func RequireFeature(feature string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if SessionStateUnavailable(r.Context()) {
				http.Error(w, "account state unavailable", http.StatusServiceUnavailable)
				return
			}
			if FeatureDisabled(r.Context(), feature) {
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// WithDisabledFeatures sets the per-user disabled feature list in a context
// for use in tests. Production code gets it from RequireAuth.
func WithDisabledFeatures(ctx context.Context, features ...string) context.Context {
	return context.WithValue(ctx, disabledFeaturesKey, features)
}

// WithSessionStateUnavailable marks a context as RequireAuth does when the live
// account state could not be read, for use in tests.
func WithSessionStateUnavailable(ctx context.Context) context.Context {
	return context.WithValue(ctx, stateUnavailableKey, true)
}
