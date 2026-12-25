package handlers

import (
	"encoding/base32"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/authlimit"
	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// ReauthLimiter is the slice of the shared login throttle that re-authentication
// uses. It shares the per-IP budget with /login, so repeated mistyped
// passwords on the settings page count against the same window.
type ReauthLimiter interface {
	RecordFailure(ip, account string)
	Succeed(ip, account string)
	IsLimited(ip string) bool
	Window() time.Duration
}

// userLocks serialises read-modify-write of a user's profile across the login
// and re-authentication handlers on this node, so two concurrent submissions
// of one TOTP code cannot both pass before either records it. It does not
// cover a second node or a follower that has not yet applied the previous
// write; a Raft compare-and-set would be needed for that.
var userLocks = struct {
	sync.Mutex
	held map[string]*userLock
}{held: map[string]*userLock{}}

// userLock is in the map only while someone holds it or waits for it: the id
// can come from the address of a request.
type userLock struct {
	sync.Mutex
	users int
}

// lockUser takes the per-user lock and returns its unlock function.
func lockUser(userID string) func() {
	userLocks.Lock()
	l := userLocks.held[userID]
	if l == nil {
		l = &userLock{}
		userLocks.held[userID] = l
	}
	l.users++
	userLocks.Unlock()

	l.Lock()
	return func() {
		l.Unlock()
		userLocks.Lock()
		defer userLocks.Unlock()
		if l.users--; l.users == 0 {
			delete(userLocks.held, userID)
		}
	}
}

// consumeSecondFactor checks code as a TOTP code newer than the last one used,
// or else as a recovery code, and applies the consumption to profile: the TOTP
// step is advanced, or the recovery code removed. The caller must persist the
// profile and must refuse the request if that write fails. The caller holds the
// per-user lock.
//
// wrong counts the wrong codes of the account, from any address: whoever gets
// this far knows the password already, so the limit per address does not stop a
// guesser with many addresses. The error is errSecondFactorBlocked when that
// count is used up, or auth.ErrBusy when the code could not be checked; in both
// cases the code was not judged.
func consumeSecondFactor(wrong *authlimit.Limiter, userID string, profile *bongov1.UserProfile, code string, now time.Time) (ok, usedRecovery bool, err error) {
	if wrong.Blocked(userID) {
		return false, false, errSecondFactorBlocked
	}
	ok, usedRecovery, err = checkSecondFactor(profile, code, now)
	switch {
	case err != nil:
	case ok:
		wrong.Forget(userID)
	default:
		wrong.Record(userID)
	}
	return ok, usedRecovery, err
}

// secondFactorMaxWrong is how many wrong codes one account may get within
// secondFactorWindow.
const (
	secondFactorMaxWrong = 10
	secondFactorWindow   = 15 * time.Minute
)

func newSecondFactorLimiter() *authlimit.Limiter {
	return authlimit.New(secondFactorMaxWrong, secondFactorWindow)
}

var errSecondFactorBlocked = errors.New("too many wrong second-factor codes for this account")

// refuseUnjudged answers a request whose credential was not checked: 429 when
// the account has used up its wrong codes, 503 when the node is busy.
func refuseUnjudged(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errSecondFactorBlocked) {
		w.Header().Set("Retry-After", strconv.Itoa(int(secondFactorWindow.Seconds())))
		http.Error(w, "Too many attempts. Please try again later.", http.StatusTooManyRequests)
		return
	}
	w.Header().Set("Retry-After", "5")
	http.Error(w, i18n.T(middleware.LocaleFromContext(r.Context()), "auth.serverBusy"), http.StatusServiceUnavailable)
}

func checkSecondFactor(profile *bongov1.UserProfile, code string, now time.Time) (ok, usedRecovery bool, err error) {
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(profile.TotpSecret)
	if step, valid := auth.ValidateTOTPStep(secret, code, now, profile.TotpLastStep); valid {
		profile.TotpLastStep = step
		return true, false, nil
	}

	matched, idx, err := auth.ValidateRecoveryCode(profile.RecoveryCodes, code)
	if err != nil || !matched {
		return false, false, err
	}
	remaining := make([]string, 0, len(profile.RecoveryCodes)-1)
	for i, c := range profile.RecoveryCodes {
		if i != idx {
			remaining = append(remaining, c)
		}
	}
	profile.RecoveryCodes = remaining
	return true, true, nil
}
