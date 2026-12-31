package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/updatecheck"
)

func TestDashboardVersionCard(t *testing.T) {
	const checked = 1796083200
	const button = `action="/admin/version/check"`
	for _, tt := range []struct {
		name    string
		running string
		off     bool
		rec     updatecheck.Record
		want    []string // message keys, or literal text with a leading "="
		absent  []string
		check   bool
	}{
		{"up to date", "v0.18.0", false, updatecheck.Record{CheckedAt: checked, Result: "ok", Latest: "0.18.0"},
			[]string{"admin.versionCheck.current", "=v0.18.0"}, []string{"admin.versionCheck.unreachable"}, true},
		{"newer", "v0.17.0", false, updatecheck.Record{CheckedAt: checked, Result: "ok", Latest: "0.18.0"},
			[]string{"=Version 0.18.0 is available"}, []string{"admin.versionCheck.current"}, true},
		{"newer, last check failed", "v0.17.0", false, updatecheck.Record{CheckedAt: checked, Result: "error", Latest: "0.18.0"},
			[]string{"=Version 0.18.0 is available", "admin.versionCheck.unreachable"}, nil, true},
		{"failed", "v0.18.0", false, updatecheck.Record{CheckedAt: checked, Result: "redirect", Latest: "0.18.0"},
			[]string{"admin.versionCheck.unknown", "admin.versionCheck.badAnswer"}, []string{"admin.versionCheck.current"}, true},
		{"never", "v0.18.0", false, updatecheck.Record{}, []string{"admin.versionCheck.notChecked"}, []string{"admin.versionCheck.last"}, true},
		{"turned off", "v0.18.0", true, updatecheck.Record{CheckedAt: checked, Result: "ok", Latest: "0.19.0"},
			[]string{"admin.versionCheck.off"}, []string{"admin.versionCheck.last"}, false},
		{"local build", "dev", false, updatecheck.Record{}, []string{"admin.versionCheck.notRelease"}, nil, false},
		{"markup in the record", "v0.18.0", false, updatecheck.Record{CheckedAt: checked, Result: "ok", Latest: "<script>alert(1)</script>"},
			[]string{"admin.versionCheck.unknown"}, []string{"=<script>alert(1)"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setRunningVersion(t, tt.running)
			env := newAdminScopeTestEnv(t)
			seedUpdateRecord(t, env, tt.rec)
			st := updateStatusFor(env, !tt.off)
			st.CheckNow = func(context.Context) error { return nil }
			env.h.SetUpdateCheck(st)
			w := httptest.NewRecorder()
			env.h.Dashboard(w, withGlobalAdmin(httptest.NewRequest(http.MethodGet, "/admin", nil), env.globalAdminID))
			body := w.Body.String()
			text := func(k string) string {
				if s, ok := strings.CutPrefix(k, "="); ok {
					return s
				}
				return i18n.T("en", k)
			}
			for _, k := range tt.want {
				if !strings.Contains(body, text(k)) {
					t.Errorf("page lacks %q", text(k))
				}
			}
			for _, k := range tt.absent {
				if strings.Contains(body, text(k)) {
					t.Errorf("page has %q", text(k))
				}
			}
			if got := strings.Contains(body, button); got != tt.check {
				t.Errorf("Check now shown = %v, want %v", got, tt.check)
			}
		})
	}
}

func TestCheckForUpdate(t *testing.T) {
	env := newAdminScopeTestEnv(t)
	calls := 0
	var result error
	st := updateStatusFor(env, true)
	st.CheckNow = func(ctx context.Context) error {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Error("no deadline")
		}
		return result
	}
	env.h.SetUpdateCheck(st)
	post := func(global bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/admin/version/check", nil)
		if global {
			r = withGlobalAdmin(r, env.globalAdminID)
		} else {
			r = withDomainAdmin1(r, env.domainAdmin1ID)
		}
		w := httptest.NewRecorder()
		env.h.CheckForUpdate(w, r)
		return w
	}

	if w := post(false); w.Code != http.StatusForbidden || calls != 0 {
		t.Fatalf("domain admin: %d, %d calls", w.Code, calls)
	}
	for _, tt := range []struct {
		err  error
		want flashKey
	}{
		{nil, flashUpdateChecked},
		{ErrUpdateCheckTooSoon, flashUpdateCheckTooSoon},
		{ErrUpdateCheckUnavailable, flashUpdateCheckUnavailable},
		{errors.New("deadline"), flashUpdateCheckUnavailable},
	} {
		result = tt.err
		w := post(true)
		if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.HasSuffix(loc, tt.want.id) {
			t.Errorf("%v: %d %s", tt.err, w.Code, loc)
		}
	}
	calls = 0
	st.Enabled = false
	if w := post(true); calls != 0 || !strings.HasSuffix(w.Header().Get("Location"), flashUpdateCheckUnavailable.id) {
		t.Errorf("turned off: %d calls, %s", calls, w.Header().Get("Location"))
	}
}
