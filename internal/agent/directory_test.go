package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/authlimit"
	bongocarddav "github.com/bongo-project/bongo/internal/carddav"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/ldapauth"
	"github.com/bongo-project/bongo/internal/ldapauth/ldaptest"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/handlers"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func dirTestAccount(t *testing.T, ps *store.PebbleStore, id, email, name string, disabled bool) {
	t.Helper()
	pb, err := proto.Marshal(&bongov1.UserProfile{Email: email, DisplayName: name, Disabled: disabled})
	if err != nil {
		t.Fatal(err)
	}
	rb, err := proto.Marshal(&bongov1.AddressRecord{UserId: id, Domain: email[strings.IndexByte(email, '@')+1:], Kind: "primary"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/user/"+id+"/profile"), pb); err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/system/address/"+email), rb); err != nil {
		t.Fatal(err)
	}
}

func dirTestLDAP(t *testing.T, srv *ldaptest.Server) *ldapauth.Directory {
	t.Helper()
	d, err := ldapauth.New(config.LDAPConfig{
		URL: srv.URL, CAFile: srv.CAFile, BindDN: "cn=svc,dc=x", BindPassword: "pw",
		UserBase: "ou=people,dc=x", UserFilter: "(objectClass=person)",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func dirTestPerson(uid, mail, name string) ldaptest.Entry {
	return ldaptest.Entry{DN: "uid=" + uid + ",ou=people,dc=x", Attrs: map[string][]string{
		"mail": {mail}, "displayName": {name}, "objectClass": {"person"},
	}}
}

func addresses(es []bongocarddav.DirectoryEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Address)
	}
	return out
}

func TestDirectorySourceMergesLocalAndLDAP(t *testing.T) {
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	const (
		u1 = "11111111-1111-4111-8111-111111111111"
		u2 = "22222222-2222-4222-8222-222222222222"
		u3 = "33333333-3333-4333-8333-333333333333"
	)
	dirTestAccount(t, ps, u1, "ann@a.test", "Ann Local", false)
	dirTestAccount(t, ps, u2, "off@a.test", "Off Local", true)
	dirTestAccount(t, ps, u3, "bob@b.test", "Bob Local", false)
	// An alias of the disabled account must not come back through LDAP.
	ab, err := proto.Marshal(&bongov1.AddressRecord{UserId: u2, Domain: "a.test", Kind: "alias"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/system/address/offalias@a.test"), ab); err != nil {
		t.Fatal(err)
	}

	srv := ldaptest.New(t, []ldaptest.Entry{
		{DN: "cn=svc,dc=x", Password: "pw"},
		dirTestPerson("ann", "ann@a.test", "Ann From LDAP"),
		dirTestPerson("off", "off@a.test", "Off From LDAP"),
		dirTestPerson("dan", "dan@a.test", "Dan Only LDAP"),
		dirTestPerson("offalias", "offalias@a.test", "Off Alias LDAP"),
		dirTestPerson("eve", "eve@b.test", "Eve B LDAP"),
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	tests := []struct {
		name   string
		ldap   *ldapauth.Directory
		domain string
		want   []string
	}{
		{"local only", nil, "a.test", []string{"ann@a.test"}},
		{"local first, ldap adds what is missing", dirTestLDAP(t, srv), "a.test", []string{"ann@a.test", "dan@a.test"}},
		{"other domain", dirTestLDAP(t, srv), "b.test", []string{"bob@b.test", "eve@b.test"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &directorySource{ps: ps, ldap: func() *ldapauth.Directory { return tt.ldap }, logger: logger}
			got, err := s.Entries(tt.domain)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(addresses(got)) != fmt.Sprint(tt.want) {
				t.Fatalf("entries = %v, want %v", addresses(got), tt.want)
			}
			// The local account's name wins over the directory's.
			for _, e := range got {
				if e.Address == "ann@a.test" && e.DisplayName != "Ann Local" {
					t.Errorf("ann's name = %q", e.DisplayName)
				}
			}
		})
	}

	t.Run("domain of a user comes from the profile", func(t *testing.T) {
		s := &directorySource{ps: ps, ldap: func() *ldapauth.Directory { return nil }, logger: logger}
		if d, err := s.DomainOf(u3); err != nil || d != "b.test" {
			t.Fatalf("DomainOf = %q, %v", d, err)
		}
		if d, err := s.DomainOf("99999999-9999-4999-8999-999999999999"); err != nil || d != "" {
			t.Fatalf("DomainOf of a missing user = %q, %v", d, err)
		}
	})

	t.Run("ldap outage gives local accounts", func(t *testing.T) {
		d := dirTestLDAP(t, srv)
		srv.Close()
		s := &directorySource{ps: ps, ldap: func() *ldapauth.Directory { return d }, logger: logger}
		got, err := s.Entries("a.test")
		if err != nil {
			t.Fatalf("an outage failed the listing: %v", err)
		}
		if fmt.Sprint(addresses(got)) != "[ann@a.test]" {
			t.Fatalf("entries = %v", addresses(got))
		}
	})
}

// addrIndexResolver is the slice of the recipient resolver compose needs, backed by
// the address index: enough for the agreement test below.
type addrIndexResolver struct{ ps *store.PebbleStore }

func (r addrIndexResolver) ResolveRecipient(email string) (string, error) {
	return r.ResolveAccount(email)
}
func (r addrIndexResolver) ResolveAccount(email string) (string, error) {
	data, err := r.ps.Get([]byte("/system/address/" + strings.ToLower(email)))
	if err != nil {
		return "", fmt.Errorf("resolve recipient: %s: not a local address", email)
	}
	var rec bongov1.AddressRecord
	if err := proto.Unmarshal(data, &rec); err != nil {
		return "", fmt.Errorf("resolve account: %s: %w", email, err)
	}
	return rec.UserId, nil
}

// The CardDAV Directory book and compose autocomplete apply one rule
// (store.DirectoryHidden / DirectoryDomainHidden): for a disabled domain both
// offer nothing, local or LDAP, and once the domain is enabled again both
// offer the same addresses.
func TestDirectoryViewsAgreeOnADisabledDomain(t *testing.T) {
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	const (
		u1 = "11111111-1111-4111-8111-111111111111"
		u2 = "22222222-2222-4222-8222-222222222222"
	)
	dirTestAccount(t, ps, u1, "anna@d.test", "Anna Local", false)
	dirTestAccount(t, ps, u2, "anne@d.test", "Anne Local", false)
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	for _, a := range [][3]string{{u1, "anna@d.test", "Anna Local"}, {u2, "anne@d.test", "Anne Local"}} {
		if err := sm.IndexProfile(a[0], a[1], a[2]); err != nil {
			t.Fatal(err)
		}
	}
	srv := ldaptest.New(t, []ldaptest.Entry{
		{DN: "cn=svc,dc=x", Password: "pw"},
		dirTestPerson("anne", "anne@d.test", "Anne From LDAP"),
		dirTestPerson("anni", "anni@d.test", "Anni Only LDAP"),
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ldap := dirTestLDAP(t, srv)
	src := &directorySource{ps: ps, ldap: func() *ldapauth.Directory { return ldap }, logger: logger}
	h := handlers.NewComposeHandler(ps, nil, nil, sm, nil, logger)
	h.SetLocalResolver(addrIndexResolver{ps: ps})
	h.SetDirectorySearch(ldap)

	cardDAV := func() []string {
		t.Helper()
		got, err := src.Entries("d.test")
		if err != nil {
			t.Fatal(err)
		}
		out := addresses(got)
		sort.Strings(out)
		return out
	}
	gal := func() []string {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/gal?q=ann", nil)
		req = req.WithContext(middleware.WithUserContext(req.Context(), u1, "anna@d.test"))
		rr := httptest.NewRecorder()
		h.GALSearch(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GAL status %d", rr.Code)
		}
		var hits []struct {
			Email string `json:"email"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &hits); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, x := range hits {
			out = append(out, x.Email)
		}
		sort.Strings(out)
		return out
	}

	for _, state := range []string{"disabled", "enabled"} {
		t.Run(state, func(t *testing.T) {
			if err := ps.Set([]byte("/system/domain/d.test"), []byte(state)); err != nil {
				t.Fatal(err)
			}
			want := "[]"
			if state == "enabled" {
				want = "[anna@d.test anne@d.test anni@d.test]"
			}
			if got := fmt.Sprint(cardDAV()); got != want {
				t.Errorf("CardDAV = %s, want %s", got, want)
			}
			if got := fmt.Sprint(gal()); got != want {
				t.Errorf("GAL = %s, want %s", got, want)
			}
		})
	}
}

// The real DAV handler refuses every write to the Directory book. This goes
// through newDAVHandlers, so it fails when the guard is not wired in.
func TestCardDAVHandlerRefusesDirectoryWrites(t *testing.T) {
	a := newDAVTestAuth(t, map[string]string{davTestUser: davTestPass})
	ps, _, applier := newRecomputeTestEnv(t)
	contacts := store.NewContactStore(ps, applier)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	backend := bongocarddav.NewBackend(contacts, nil, logger)
	ag := &Agent{Store: ps, logger: logger}
	ag.wireCardDAVDirectory(backend)
	h, _ := newDAVHandlers(a, backend, nil, authlimit.New(davMaxAuthFailures, time.Minute), logger)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	do := func(method, path, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(davTestUser, davTestPass)
		req.Header.Set("Content-Type", "application/xml")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	base := "/carddav/uid1/addressbooks/directory/"
	for _, tt := range []struct{ method, path string }{
		{"PUT", base + "x.vcf"},
		{"DELETE", base + "x.vcf"},
		{"DELETE", base},
		{"MKCOL", base},
		{"PROPPATCH", base},
		// Spellings the guard must see through (TestDirectoryGuardPathVariants
		// in internal/carddav has the full matrix).
		{"PUT", "/carddav/uid1/addressbooks//directory/x.vcf"},
		{"DELETE", "/carddav/uid1/addressbooks/directory//"},
		{"MKCOL", "/carddav/uid1/addressbooks/%64irectory"},
		{"PROPPATCH", "/carddav/uid1/AddressBooks/DIRECTORY/"},
	} {
		if got := do(tt.method, tt.path, "<x/>"); got != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403", tt.method, tt.path, got)
		}
	}
	if got := do("PROPFIND", base, ""); got != http.StatusMultiStatus {
		t.Errorf("PROPFIND directory = %d, want 207", got)
	}
	if got := do("PROPFIND", "/carddav/uid1/addressbooks/", ""); got != http.StatusMultiStatus {
		t.Errorf("PROPFIND home = %d", got)
	}
}

// The compose handler built by startup gets the autocomplete budget, and a
// missing directory (an edge or agent node, no auth.ldap) is not a typed nil.
func TestWireComposeDirectory(t *testing.T) {
	ps, err := store.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := handlers.NewComposeHandler(ps, nil, nil, sm, nil, logger)
	a := &Agent{Store: ps, logger: logger}
	a.wireComposeDirectory(h)

	call := func() int {
		req := httptest.NewRequest("GET", "/api/gal?q=ab", nil)
		req = req.WithContext(middleware.WithUserContext(req.Context(), "u1", "u1@a.test"))
		rr := httptest.NewRecorder()
		h.GALSearch(rr, req)
		return rr.Code
	}
	for i := range handlers.GALRequestsPerHour {
		if got := call(); got != http.StatusOK {
			t.Fatalf("call %d = %d", i+1, got)
		}
	}
	if got := call(); got != http.StatusTooManyRequests {
		t.Fatalf("call over the budget = %d, want 429", got)
	}
}
