package handlers

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

type journalEnv struct {
	h    *AdminJournalHandler
	ps   *store.PebbleStore
	js   *store.JournalStore
	logs *bytes.Buffer
	ids  map[string]string
}

func newJournalAdminEnv(t *testing.T, applier store.RaftApplier) *journalEnv {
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

	addrs := store.NewAddressStore(ps, direct, nil)
	ids := map[string]string{}
	account := func(id, email, kind string, disabled bool) {
		data, err := proto.Marshal(&bongov1.UserProfile{Email: email, Kind: kind, Disabled: disabled})
		if err != nil {
			t.Fatal(err)
		}
		put("/user/"+id+"/profile", string(data))
		if err := addrs.Put(email, &bongov1.AddressRecord{UserId: id, Kind: "primary"}); err != nil {
			t.Fatal(err)
		}
		ids[email] = id
	}
	account("u-jrnl", "journal@example.com", "", false)
	account("u-dis", "archive@example.com", "", true)
	account("u-res", "room@example.com", "resource", false)
	account("u-shr", "team@example.com", "shared", false)
	account("u-other", "journal@other.test", "", false)
	if err := addrs.Put("everyone@example.com", &bongov1.AddressRecord{Kind: store.AddressKindGroup, GroupId: "g1"}); err != nil {
		t.Fatal(err)
	}
	if applier == nil {
		applier = direct
	}
	logs := &bytes.Buffer{}
	js := store.NewJournalStore(ps, applier)
	h := NewAdminJournalHandler(js, ps, addrs, slog.New(slog.NewTextHandler(logs, nil)))
	return &journalEnv{h: h, ps: ps, js: js, logs: logs, ids: ids}
}

func (e *journalEnv) do(method, domain string, scope middleware.AdminScope, form url.Values) *httptest.ResponseRecorder {
	var r *http.Request
	if method == http.MethodPost {
		r = httptest.NewRequest(method, "/admin/domains/"+domain+"/journal", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, "/admin/domains/"+domain+"/journal", nil)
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

func jform(mode, address string) url.Values {
	return url.Values{"mode": {mode}, "address": {address}}
}

func (e *journalEnv) stored(t *testing.T, domain string) *bongov1.JournalSetting {
	t.Helper()
	j, err := e.js.Get(domain)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestJournalScopeMatrix(t *testing.T) {
	e := newJournalAdminEnv(t, nil)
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
		{"path trick", "example.com/quota", globalAdminScope(), http.StatusForbidden},
	}
	var forbidden []string
	for _, tt := range tests {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(tt.name+" "+method, func(t *testing.T) {
				w := e.do(method, tt.domain, tt.scope, jform("local", "journal@example.com"))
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
	for _, d := range []string{"other.test", "nowhere.test", "alias.test"} {
		if e.stored(t, d) != nil {
			t.Errorf("setting written for %s", d)
		}
	}
}

func TestJournalSaveMatrix(t *testing.T) {
	type pre struct{ setting *bongov1.JournalSetting }
	tests := []struct {
		name    string
		scope   middleware.AdminScope
		domain  string
		pre     *bongov1.JournalSetting
		form    url.Values
		status  int
		want    *bongov1.JournalSetting // nil: nothing stored; compared on mode, address and user id
		wantMsg string
	}{
		{name: "domain admin: local account in the domain", scope: domainAdminScope("example.com"), domain: "example.com",
			form: jform("local", "Journal@Example.com"), status: http.StatusSeeOther,
			want: &bongov1.JournalSetting{Enabled: true, Address: "journal@example.com", UserId: "u-jrnl"}},
		{name: "domain admin: a disabled account is allowed", scope: domainAdminScope("example.com"), domain: "example.com",
			form: jform("local", "archive@example.com"), status: http.StatusSeeOther,
			want: &bongov1.JournalSetting{Enabled: true, Address: "archive@example.com", UserId: "u-dis"}},
		{name: "domain admin: local account of another domain", scope: domainAdminScope("example.com"), domain: "example.com",
			form: jform("local", "journal@other.test"), status: http.StatusUnprocessableEntity},
		{name: "domain admin: unknown address answers like another domain", scope: domainAdminScope("example.com"), domain: "example.com",
			form: jform("local", "nobody@example.com"), status: http.StatusUnprocessableEntity},
		{name: "domain admin: external is forbidden", scope: domainAdminScope("example.com"), domain: "example.com",
			form: jform("external", "archive@vendor.example"), status: http.StatusForbidden},
		{name: "domain admin: cannot change an external setting", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"},
			form: jform("local", "journal@example.com"), status: http.StatusForbidden,
			want: &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}},
		{name: "domain admin: cannot turn an external setting off", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"},
			form: jform("off", ""), status: http.StatusForbidden,
			want: &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}},
		{name: "domain admin: can turn a local setting off", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "journal@example.com", UserId: "u-jrnl"},
			form: jform("off", ""), status: http.StatusSeeOther, want: &bongov1.JournalSetting{}},
		{name: "domain admin: cannot change a local setting on another domain's account", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"},
			form: jform("local", "journal@example.com"), status: http.StatusForbidden,
			want: &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"}},
		{name: "domain admin: cannot turn off a local setting on another domain's account", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"},
			form: jform("off", ""), status: http.StatusForbidden,
			want: &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"}},
		{name: "domain admin: can repair a setting whose own-domain account is gone", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "gone@example.com", UserId: "u-gone"},
			form: jform("local", "journal@example.com"), status: http.StatusSeeOther,
			want: &bongov1.JournalSetting{Enabled: true, Address: "journal@example.com", UserId: "u-jrnl"}},
		{name: "domain admin: cannot change a setting whose other-domain account is gone", scope: domainAdminScope("example.com"), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "gone@other.test", UserId: "u-gone"},
			form: jform("off", ""), status: http.StatusForbidden,
			want: &bongov1.JournalSetting{Enabled: true, Address: "gone@other.test", UserId: "u-gone"}},
		{name: "global: changes a local setting on another domain's account", scope: globalAdminScope(), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"},
			form: jform("off", ""), status: http.StatusSeeOther, want: &bongov1.JournalSetting{}},
		{name: "global: external address", scope: globalAdminScope(), domain: "example.com",
			form: jform("external", "Archive@Vendor.example"), status: http.StatusSeeOther,
			want: &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}},
		{name: "global: local account of another domain", scope: globalAdminScope(), domain: "example.com",
			form: jform("local", "journal@other.test"), status: http.StatusSeeOther,
			want: &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"}},
		{name: "global: changes an external setting", scope: globalAdminScope(), domain: "example.com",
			pre:  &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"},
			form: jform("local", "journal@example.com"), status: http.StatusSeeOther,
			want: &bongov1.JournalSetting{Enabled: true, Address: "journal@example.com", UserId: "u-jrnl"}},
		{name: "resource account is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("local", "room@example.com"), status: http.StatusUnprocessableEntity},
		{name: "shared inbox is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("local", "team@example.com"), status: http.StatusUnprocessableEntity},
		{name: "group address is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("local", "everyone@example.com"), status: http.StatusUnprocessableEntity},
		{name: "external address on a hosted domain is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("external", "someone@other.test"), status: http.StatusUnprocessableEntity},
		{name: "display name is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("external", "Archive <archive@vendor.example>"), status: http.StatusUnprocessableEntity},
		{name: "header injection is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("external", "a@vendor.example\r\nBcc: evil@x.example"), status: http.StatusUnprocessableEntity},
		{name: "unknown mode is refused", scope: globalAdminScope(), domain: "example.com",
			form: jform("everything", "journal@example.com"), status: http.StatusBadRequest},
		{name: "off with nothing set writes nothing", scope: globalAdminScope(), domain: "example.com",
			form: jform("off", ""), status: http.StatusSeeOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newJournalAdminEnv(t, nil)
			if tt.pre != nil {
				if err := e.js.Put(tt.domain, tt.pre, "setup"); err != nil {
					t.Fatal(err)
				}
			}
			w := e.do(http.MethodPost, tt.domain, tt.scope, tt.form)
			if w.Code != tt.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tt.status, w.Body.String())
			}
			got := e.stored(t, tt.domain)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("setting stored: %+v", got)
				}
				return
			}
			if got == nil || got.Enabled != tt.want.Enabled || got.Address != tt.want.Address || got.UserId != tt.want.UserId {
				t.Fatalf("stored %+v, want %+v", got, tt.want)
			}
			if tt.status == http.StatusSeeOther && got.UpdatedBy != "admin-id" {
				t.Errorf("updated_by %q", got.UpdatedBy)
			}
		})
	}
}

func TestJournalAuditLog(t *testing.T) {
	e := newJournalAdminEnv(t, nil)
	if w := e.do(http.MethodPost, "example.com", globalAdminScope(), jform("external", "archive@vendor.example")); w.Code != http.StatusSeeOther {
		t.Fatalf("status %d", w.Code)
	}
	if w := e.do(http.MethodPost, "example.com", globalAdminScope(), jform("local", "journal@example.com")); w.Code != http.StatusSeeOther {
		t.Fatalf("status %d", w.Code)
	}
	logs := e.logs.String()
	for _, want := range []string{
		"journal: setting changed", "admin=admin-id", "domain=example.com",
		"old_mode=off", "new_mode=external", "new_address=archive@vendor.example",
		"old_mode=external", "new_mode=local", "old_address=archive@vendor.example", "new_address=journal@example.com",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("audit log lacks %q:\n%s", want, logs)
		}
	}
	// A refused change is not an audit entry.
	e.logs.Reset()
	_ = e.do(http.MethodPost, "example.com", domainAdminScope("example.com"), jform("external", "x@vendor.example"))
	if strings.Contains(e.logs.String(), "setting changed") {
		t.Error("a refused change was logged as a change")
	}
}

func TestJournalWriteErrorIs500(t *testing.T) {
	e := newJournalAdminEnv(t, attFailingApplier{})
	w := e.do(http.MethodPost, "example.com", globalAdminScope(), jform("local", "journal@example.com"))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", w.Code)
	}
	if strings.Contains(e.logs.String(), "setting changed") {
		t.Error("a failed write was audit-logged as a change")
	}
}

func TestJournalPageStatesTheConsequences(t *testing.T) {
	e := newJournalAdminEnv(t, nil)
	body := e.do(http.MethodGet, "example.com", globalAdminScope(), nil).Body.String()
	for _, want := range []string{"temporary error", "cannot see or turn off", "local law", "upgrade every node", "no storage quota",
		"addressed only to the journal address", "outside every user&#39;s send limits and group fan-out caps",
		"DKIM-signed as postmaster@", "nobody authenticated", "reset its password and read this domain&#39;s mail"} {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
			t.Errorf("page does not say %q", want)
		}
	}
	// Only a global administrator is offered the external option.
	if !strings.Contains(body, `value="external"`) {
		t.Error("global admin is not offered the external option")
	}
	if strings.Contains(e.do(http.MethodGet, "example.com", domainAdminScope("example.com"), nil).Body.String(), `value="external"`) {
		t.Error("domain admin is offered the external option")
	}
}

func TestJournalPageShowsExternalReadOnlyToDomainAdmin(t *testing.T) {
	e := newJournalAdminEnv(t, nil)
	if err := e.js.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "archive@vendor.example"}, "x"); err != nil {
		t.Fatal(err)
	}
	body := e.do(http.MethodGet, "example.com", domainAdminScope("example.com"), nil).Body.String()
	if !strings.Contains(body, "archive@vendor.example") || strings.Contains(body, `name="mode"`) {
		t.Errorf("domain admin must see the external setting read only:\n%s", body)
	}
}

func TestJournalPageShowsOtherDomainAccountReadOnlyToDomainAdmin(t *testing.T) {
	e := newJournalAdminEnv(t, nil)
	if err := e.js.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "journal@other.test", UserId: "u-other"}, "x"); err != nil {
		t.Fatal(err)
	}
	body := e.do(http.MethodGet, "example.com", domainAdminScope("example.com"), nil).Body.String()
	if !strings.Contains(body, "journal@other.test") || strings.Contains(body, `name="mode"`) {
		t.Errorf("domain admin must see another domain's journal account read only:\n%s", body)
	}
	if body := e.do(http.MethodGet, "example.com", globalAdminScope(), nil).Body.String(); !strings.Contains(body, `name="mode"`) {
		t.Error("global admin must be able to edit the setting")
	}
}

func TestJournalPageWarnsWhenTheAccountIsGone(t *testing.T) {
	e := newJournalAdminEnv(t, nil)
	if err := e.js.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "gone@example.com", UserId: "u-gone"}, "x"); err != nil {
		t.Fatal(err)
	}
	if body := e.do(http.MethodGet, "example.com", globalAdminScope(), nil).Body.String(); !strings.Contains(body, "no longer exists") {
		t.Error("page does not warn that the journal account is gone")
	}
}

func TestDeleteUserRefusedForJournalAccount(t *testing.T) {
	h, applier, _ := newAdminDeleteTestHandler(t)
	js := store.NewJournalStore(h.store, applier)
	h.SetJournalStore(js)
	victimID, err := auth.CreateUser(applier, h.metadata, "journal@example.com", "Journal", "victimpass123", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := js.Put("example.com", &bongov1.JournalSetting{Enabled: true, Address: "journal@example.com", UserId: victimID}, "x"); err != nil {
		t.Fatal(err)
	}
	rec := deleteUserRequest(t, h, victimID, "some-other-admin-id")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if _, err := h.store.Get([]byte("/user/" + victimID + "/profile")); err != nil {
		t.Fatal("the journal account was deleted")
	}
	// Once the setting is off, the account can go.
	if err := js.Put("example.com", &bongov1.JournalSetting{}, "x"); err != nil {
		t.Fatal(err)
	}
	if rec := deleteUserRequest(t, h, victimID, "some-other-admin-id"); rec.Code == http.StatusConflict {
		t.Fatalf("still refused after journaling was turned off")
	}
}
