package middleware

import (
	"context"
	"testing"
	"time"
)

func TestSessionStandsUntilItExpires(t *testing.T) {
	now := time.Now()
	live := func(string) LiveSessionState { return LiveSessionState{Found: true} }
	for _, stateFn := range []func(string) LiveSessionState{nil, live} {
		if !sessionStands(&SessionData{Exp: now.Add(time.Hour).Unix()}, false, stateFn) {
			t.Error("a valid session does not stand")
		}
		if sessionStands(&SessionData{Exp: now.Add(-time.Hour).Unix()}, false, stateFn) {
			t.Error("an expired session stands")
		}
	}
	if !SessionStillValid(context.Background()) {
		t.Error("a request without RequireAuth has no session to end")
	}
}
