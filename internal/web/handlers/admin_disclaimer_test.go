package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

type discEnv struct {
	h   *AdminDisclaimerHandler
	ps  *store.PebbleStore
	dis *store.DisclaimerStore
}

func newDiscEnv(t *testing.T, applier store.RaftApplier) *discEnv {
	t.Helper()
	ps, err := store.NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	direct := &directApplierTags{ps: ps}
	put := func(k, v string) {
		if err := direct.ApplyCommand(&bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: []byte(k), Value: []byte(v)}, 0); err != nil {
			t.Fatal(err)
		}
	}
	put("/system/domain/example.com", "enabled")
	put("/system/domain/other.test", "enabled")
	put("/system/domain/alias.test", "enabled")
	put("/system/domain/alias.test/alias_of", "example.com")
	if applier == nil {
		applier = direct
	}
	d := store.NewDisclaimerStore(ps, applier)
	return &discEnv{h: NewAdminDisclaimerHandler(d, ps, discardLogger()), ps: ps, dis: d}
}

func (e *discEnv) do(method, domain string, scope middleware.AdminScope, form url.Values) *httptest.ResponseRecorder {
	var r *http.Request
	if method == http.MethodPost {
		r = httptest.NewRequest(method, "/admin/domains/"+domain+"/disclaimer", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, "/admin/domains/"+domain+"/disclaimer", nil)
	}
	ctx := middleware.WithUserContext(r.Context(), "admin-id", "admin@example.com")
	ctx = middleware.WithAdminScopeContext(ctx, scope)
	r = withChiParam(r.WithContext(ctx), "domain", domain)
	w := httptest.NewRecorder()
	if method == http.MethodPost {
		e.h.Save(w, r)
	} else {
		e.h.Show(w, r)
	}
	return w
}

func discForm() url.Values {
	return url.Values{"enabled": {"1"}, "external_only": {"1"}, "text": {"Confidential.\r\nSecond line"}, "html": {`<p>Confidential <script>bad()</script><b>mail</b></p>`}}
}

func TestDisclaimerScopeMatrix(t *testing.T) {
	e := newDiscEnv(t, nil)
	tests := []struct {
		name   string
		domain string
		scope  middleware.AdminScope
		status int
	}{
		{"global, own domain", "example.com", globalAdminScope(), http.StatusOK},
		{"global, missing domain", "nowhere.test", globalAdminScope(), http.StatusNotFound},
		{"global, alias domain", "alias.test", globalAdminScope(), http.StatusBadRequest},
		{"domain admin, own domain", "example.com", domainAdminScope("example.com"), http.StatusOK},
		{"domain admin, other domain", "other.test", domainAdminScope("example.com"), http.StatusForbidden},
		{"domain admin, missing domain", "nowhere.test", domainAdminScope("example.com"), http.StatusForbidden},
		{"domain admin, missing but granted", "gone.test", domainAdminScope("gone.test"), http.StatusForbidden},
	}
	var forbidden []string
	for _, tt := range tests {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(tt.name+" "+method, func(t *testing.T) {
				w := e.do(method, tt.domain, tt.scope, discForm())
				want := tt.status
				if method == http.MethodPost && want == http.StatusOK {
					want = http.StatusSeeOther
				}
				if w.Code != want {
					t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body.String())
				}
				if want == http.StatusForbidden {
					forbidden = append(forbidden, w.Body.String())
				}
			})
		}
	}
	for _, b := range forbidden {
		if b != forbidden[0] {
			t.Errorf("403 bodies differ: %q vs %q", b, forbidden[0])
		}
	}
	for _, d := range []string{"other.test", "nowhere.test", "alias.test", "gone.test"} {
		if v, _ := e.dis.Get(d); v != nil {
			t.Errorf("disclaimer written for %s", d)
		}
	}
}

func TestDisclaimerSaveStoresSanitised(t *testing.T) {
	e := newDiscEnv(t, nil)
	w := e.do(http.MethodPost, "example.com", domainAdminScope("example.com"), discForm())
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "sanitised=1") {
		t.Fatalf("status %d loc %q", w.Code, w.Header().Get("Location"))
	}
	if _, err := e.ps.Get(store.DisclaimerKey("example.com")); err != nil {
		t.Fatalf("key not written: %v", err)
	}
	d, err := e.dis.Get("example.com")
	if err != nil || d == nil {
		t.Fatalf("Get: %v %v", d, err)
	}
	if strings.Contains(d.Html, "script") || !strings.Contains(d.Html, "<b>mail</b>") || d.Text != "Confidential.\nSecond line" || d.AllRecipients || !d.Enabled || d.UpdatedBy != "admin-id" {
		t.Errorf("stored %+v", d)
	}
	// Unchecked external-only means every recipient.
	f := discForm()
	f.Del("external_only")
	e.do(http.MethodPost, "example.com", globalAdminScope(), f)
	if d, _ := e.dis.Get("example.com"); d == nil || !d.AllRecipients {
		t.Errorf("all recipients not stored: %+v", d)
	}
}

func TestDisclaimerPageEscapesHTML(t *testing.T) {
	e := newDiscEnv(t, nil)
	if err := e.dis.Put("example.com", &bongov1.DomainDisclaimer{Enabled: true, Html: "<p>Hi <b>there</b></p>"}, "x"); err != nil {
		t.Fatal(err)
	}
	body := e.do(http.MethodGet, "example.com", globalAdminScope(), nil).Body.String()
	if strings.Contains(body, "<p>Hi <b>there</b></p>") || !strings.Contains(body, "&lt;p&gt;Hi &lt;b&gt;there") {
		t.Errorf("stored HTML must be shown escaped: %s", body)
	}
	if !strings.Contains(body, `name="external_only" value="1" checked`) {
		t.Error("external recipients only is the default")
	}
}

func TestDisclaimerFieldErrors(t *testing.T) {
	e := newDiscEnv(t, nil)
	tests := []struct {
		name string
		set  func(url.Values)
		msg  string
	}{
		{"control char", func(v url.Values) { v.Set("text", "a\x00b") }, "without control characters"},
		{"too long", func(v url.Values) { v.Set("text", strings.Repeat("a", store.MaxDisclaimerBytes+1)) }, "at most 8 KiB"},
		{"empty", func(v url.Values) { v.Set("text", ""); v.Set("html", "") }, "needs text or HTML"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := discForm()
			tt.set(f)
			w := e.do(http.MethodPost, "example.com", globalAdminScope(), f)
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), tt.msg) {
				t.Fatalf("status %d, body lacks %q", w.Code, tt.msg)
			}
			if d, _ := e.dis.Get("example.com"); d != nil {
				t.Errorf("an invalid form wrote %+v", d)
			}
		})
	}
}

func TestDisclaimerFailedWriteFailsRequest(t *testing.T) {
	e := newDiscEnv(t, attFailingApplier{})
	if w := e.do(http.MethodPost, "example.com", globalAdminScope(), discForm()); w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", w.Code)
	}
}
