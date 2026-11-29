package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/ldapauth"
	"github.com/bongo-project/bongo/internal/ldapauth/ldaptest"
	"github.com/bongo-project/bongo/internal/mail"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	galSvcDN   = "cn=svc,dc=example,dc=com"
	galSvcPass = "svc-pw"
	galBase    = "ou=people,dc=example,dc=com"
)

func galPerson(uid, mail, name string) ldaptest.Entry {
	attrs := map[string][]string{"mail": {mail}, "objectClass": {"person"}}
	if name != "" {
		attrs["displayName"] = []string{name}
	}
	return ldaptest.Entry{DN: "uid=" + uid + "," + galBase, Attrs: attrs}
}

// galLocalResolver resolves addresses of local accounts.
type galLocalResolver map[string]string

func (m galLocalResolver) ResolveRecipient(email string) (string, error) {
	return m.ResolveAccount(email)
}
func (m galLocalResolver) ResolveAccount(email string) (string, error) {
	if id, ok := m[strings.ToLower(email)]; ok {
		if id == "u-dis" {
			// What the production resolver answers for a disabled account.
			return "", fmt.Errorf("resolve recipient: %s: %w", email, store.ErrRecipientUnavailable)
		}
		return id, nil
	}
	return "", fmt.Errorf("not local")
}

type galDirEnv struct {
	ch  *ComposeHandler
	ldp *ldaptest.Server
	dir *ldapauth.Directory
}

func newLDAPDirectory(t *testing.T, srv *ldaptest.Server) *ldapauth.Directory {
	t.Helper()
	d, err := ldapauth.New(config.LDAPConfig{
		URL: srv.URL, CAFile: srv.CAFile, BindDN: galSvcDN, BindPassword: galSvcPass,
		UserBase: galBase, UserFilter: "(objectClass=person)",
	}, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func putGALProfile(t *testing.T, ps *store.PebbleStore, id, email string, disabled bool) {
	t.Helper()
	b, err := proto.Marshal(&bongov1.UserProfile{Email: email, Disabled: disabled})
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/user/"+id+"/profile"), b); err != nil {
		t.Fatal(err)
	}
}

func newGALDirEnv(t *testing.T, extra ...ldaptest.Entry) *galDirEnv {
	t.Helper()
	ps, err := store.NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	putGALProfile(t, ps, "u-anna", "anna@a.test", false)
	putGALProfile(t, ps, "u-bob", "bob@b.test", false)
	putGALProfile(t, ps, "u-dis", "dis@a.test", true)
	putGALProfile(t, ps, "u-loc", "loc@a.test", false)

	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	for _, e := range [][3]string{
		{"u-anna", "anna@a.test", "Anna A"},
		{"u-loc", "loc@a.test", "Local Lena"},
	} {
		if err := sm.IndexProfile(e[0], e[1], e[2]); err != nil {
			t.Fatal(err)
		}
	}

	entries := []ldaptest.Entry{
		{DN: galSvcDN, Password: galSvcPass},
		galPerson("loc", "loc@a.test", "Lena From Directory"),
		galPerson("dis", "dis@a.test", "Dis From Directory"),
		galPerson("dira", "dira@a.test", "Dir A"),
		galPerson("dirb", "dirb@b.test", "Dir B"),
		galPerson("dirmulti", "dirmulti@b.test", "Dir Multi"),
	}
	entries = append(entries, extra...)
	srv := ldaptest.New(t, entries)
	dir := newLDAPDirectory(t, srv)

	ch := NewComposeHandler(ps, nil, nil, sm, nil, discardLogger())
	ch.SetLocalResolver(galLocalResolver{
		"anna@a.test": "u-anna", "loc@a.test": "u-loc", "dis@a.test": "u-dis", "bob@b.test": "u-bob",
	})
	ch.SetDirectorySearch(dir)
	return &galDirEnv{ch: ch, ldp: srv, dir: dir}
}

type galHit struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Source      string `json:"source"`
}

func (e *galDirEnv) get(t *testing.T, userID, email, query string) (*httptest.ResponseRecorder, []galHit) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/gal?"+query, nil)
	req = req.WithContext(middleware.WithUserContext(req.Context(), userID, email))
	rr := httptest.NewRecorder()
	e.ch.GALSearch(rr, req)
	var got []galHit
	if rr.Code == http.StatusOK || rr.Code == http.StatusTooManyRequests {
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("%v: %s", err, rr.Body.String())
		}
	}
	return rr, got
}

func (e *galDirEnv) q(t *testing.T, userID, email, q string) []galHit {
	t.Helper()
	rr, got := e.get(t, userID, email, "q="+url.QueryEscape(q))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	return got
}

func emailsOf(hits []galHit) []string {
	var out []string
	for _, h := range hits {
		out = append(out, h.Email)
	}
	return out
}

func TestGALSearchDirectoryIsScopedToTheCallersDomain(t *testing.T) {
	e := newGALDirEnv(t)

	a := e.q(t, "u-anna", "anna@a.test", "dir")
	if got := emailsOf(a); len(got) != 1 || got[0] != "dira@a.test" {
		t.Fatalf("a.test caller saw %v, want only dira@a.test", got)
	}
	if a[0].Source != "gal" || a[0].DisplayName != "Dir A" {
		t.Fatalf("directory hit = %+v", a[0])
	}
	b := e.q(t, "u-bob", "bob@b.test", "dir")
	got := emailsOf(b)
	if len(got) != 2 {
		t.Fatalf("b.test caller saw %v, want dirb and dirmulti", got)
	}
	for _, g := range got {
		if !strings.HasSuffix(g, "@b.test") {
			t.Fatalf("b.test caller saw %q", g)
		}
	}
	// The domain comes from the stored profile, not the session's email: a
	// session that claims another domain does not widen the directory scope.
	spoof := e.q(t, "u-anna", "anna@b.test", "dir")
	for _, h := range spoof {
		if strings.HasSuffix(h.Email, "@b.test") {
			t.Fatalf("session email steered the directory search: %v", emailsOf(spoof))
		}
	}
	// A caller whose profile is gone gets no directory entries at all.
	if got := e.q(t, "u-ghost", "ghost@a.test", "dir"); len(got) != 0 {
		t.Fatalf("a caller with no profile saw %v", emailsOf(got))
	}
}

func TestGALSearchDirectoryAgainstALooseServer(t *testing.T) {
	// A server that ignores the filter returns everything; nothing of another
	// domain may reach the caller.
	e := newGALDirEnv(t)
	loose := ldaptest.New(t, []ldaptest.Entry{
		{DN: galSvcDN, Password: galSvcPass},
		galPerson("x1", "dira@a.test", "Dir A"),
		galPerson("x2", "dirb@b.test", "Dir B"),
	}, ldaptest.WithIgnoreFilter())
	e.ch.SetDirectorySearch(newLDAPDirectory(t, loose))
	got := e.q(t, "u-anna", "anna@a.test", "zz")
	for _, h := range got {
		if strings.HasSuffix(h.Email, "@b.test") {
			t.Fatalf("a loose server leaked %q", h.Email)
		}
	}
	if len(got) != 1 {
		t.Fatalf("got %v", emailsOf(got))
	}
}

func TestGALSearchDirectoryDeduplicatesAgainstLocalAccounts(t *testing.T) {
	e := newGALDirEnv(t)
	got := e.q(t, "u-anna", "anna@a.test", "lo")
	n := 0
	for _, h := range got {
		if h.Email == "loc@a.test" {
			n++
			if h.DisplayName != "Local Lena" {
				t.Errorf("the local account lost to the directory: %+v", h)
			}
		}
	}
	if n != 1 {
		t.Fatalf("loc@a.test offered %d times: %v", n, emailsOf(got))
	}
}

func TestGALSearchDirectoryOmitsLocallyDisabledAccounts(t *testing.T) {
	e := newGALDirEnv(t)
	for _, h := range e.q(t, "u-anna", "anna@a.test", "dis") {
		if h.Email == "dis@a.test" {
			t.Fatalf("a disabled account came back through the directory: %+v", h)
		}
	}
}

// errResolver answers one address with an injected error and everything else
// as a plain miss, which is what the production resolver gives for an address
// that is not local.
type errResolver struct {
	addr string
	err  error
}

func (r errResolver) ResolveRecipient(email string) (string, error) { return r.ResolveAccount(email) }
func (r errResolver) ResolveAccount(email string) (string, error) {
	if strings.EqualFold(email, r.addr) {
		return "", r.err
	}
	return "", fmt.Errorf("resolve recipient: %s: not a local address", email)
}

// localAccountBlocksHit fails closed: only a plain miss lets a directory entry
// through; a failed store read, an unavailable account or a group blocks it.
func TestGALSearchDirectoryFailsClosedOnResolverErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantShown bool
	}{
		{"plain miss is offered", fmt.Errorf("resolve recipient: dira@a.test: not a local address"), true},
		{"store read failure blocks", fmt.Errorf("resolve account: dira@a.test: %w", errors.New("injected pebble failure")), false},
		{"unavailable blocks", fmt.Errorf("resolve recipient: dira@a.test: %w", store.ErrRecipientUnavailable), false},
		{"group blocks", &store.GroupRecipientError{Email: "dira@a.test", GroupID: "g1"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newGALDirEnv(t)
			e.ch.SetLocalResolver(errResolver{addr: "dira@a.test", err: tt.err})
			shown := false
			for _, h := range e.q(t, "u-anna", "anna@a.test", "dir") {
				if h.Email == "dira@a.test" {
					shown = true
				}
			}
			if shown != tt.wantShown {
				t.Fatalf("dira@a.test shown = %v, want %v", shown, tt.wantShown)
			}
		})
	}
}

// A profile that cannot be read (here: a value that is not a profile) blocks
// the entry too.
func TestGALSearchDirectoryFailsClosedOnProfileReadError(t *testing.T) {
	e := newGALDirEnv(t)
	if err := e.ch.pebble.Set([]byte("/user/u-dira/profile"), []byte{0xff, 0xff, 0xff}); err != nil {
		t.Fatal(err)
	}
	e.ch.SetLocalResolver(galLocalResolver{"anna@a.test": "u-anna", "dira@a.test": "u-dira"})
	for _, h := range e.q(t, "u-anna", "anna@a.test", "dir") {
		if h.Email == "dira@a.test" {
			t.Fatalf("an unreadable profile let the directory entry through: %+v", h)
		}
	}
}

// On a disabled domain the GAL offers nothing, local or directory; an account
// whose primary domain is disabled does not come back through an alias on an
// enabled one.
func TestGALSearchDirectoryHidesDisabledDomains(t *testing.T) {
	e := newGALDirEnv(t)
	if err := e.ch.pebble.Set([]byte("/system/domain/a.test"), []byte("disabled")); err != nil {
		t.Fatal(err)
	}
	if got := e.q(t, "u-anna", "anna@a.test", "dir"); len(got) != 0 {
		t.Fatalf("disabled domain, directory: %v", emailsOf(got))
	}
	if got := e.q(t, "u-anna", "anna@a.test", "lo"); len(got) != 0 {
		t.Fatalf("disabled domain, local: %v", emailsOf(got))
	}

	// dirb@b.test is an alias of an account whose primary domain c.test is
	// disabled: hidden. b.test itself is enabled.
	putGALProfile(t, e.ch.pebble, "u-c", "carl@c.test", false)
	if err := e.ch.pebble.Set([]byte("/system/domain/c.test"), []byte("disabled")); err != nil {
		t.Fatal(err)
	}
	e.ch.SetLocalResolver(galLocalResolver{"bob@b.test": "u-bob", "dirb@b.test": "u-c"})
	got := emailsOf(e.q(t, "u-bob", "bob@b.test", "dir"))
	if fmt.Sprint(got) != "[dirmulti@b.test]" {
		t.Fatalf("b.test caller saw %v, want only dirmulti@b.test", got)
	}
}

func TestGALSearchDirectoryFillsNoMoreThanTenGALEntries(t *testing.T) {
	var extra []ldaptest.Entry
	for i := range 15 {
		extra = append(extra, galPerson(fmt.Sprintf("many%02d", i), fmt.Sprintf("many%02d@a.test", i), ""))
	}
	e := newGALDirEnv(t, extra...)
	got := e.q(t, "u-anna", "anna@a.test", "many")
	if len(got) != 10 {
		t.Fatalf("got %d entries, want 10: %v", len(got), emailsOf(got))
	}
	// Local accounts take the room first: with two local matches the answer
	// is still ten, and the local ones come first.
	for _, l := range [][3]string{{"u-m1", "many.local1@a.test", "Many Local One"}, {"u-m2", "many.local2@a.test", "Many Local Two"}} {
		if err := e.ch.search.IndexProfile(l[0], l[1], l[2]); err != nil {
			t.Fatal(err)
		}
	}
	got = e.q(t, "u-anna", "anna@a.test", "many")
	if len(got) != 10 {
		t.Fatalf("got %d entries, want 10: %v", len(got), emailsOf(got))
	}
	locals := 0
	for i, h := range got {
		if strings.HasPrefix(h.Email, "many.local") {
			locals++
			if i >= 2 {
				t.Errorf("local account %q after directory entries: %v", h.Email, emailsOf(got))
			}
		}
	}
	if locals != 2 {
		t.Fatalf("%d local accounts in %v, want 2", locals, emailsOf(got))
	}
}

func TestGALSearchDirectoryOutageGivesLocalResults(t *testing.T) {
	e := newGALDirEnv(t)
	e.ldp.Close()
	rr, got := e.get(t, "u-anna", "anna@a.test", "q=lo")
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d during an outage", rr.Code)
	}
	if emails := emailsOf(got); len(emails) != 1 || emails[0] != "loc@a.test" {
		t.Fatalf("outage answer = %v, want the local account only", emails)
	}
}

func TestGALSearchWithoutADirectoryIsUnchanged(t *testing.T) {
	e := newGALDirEnv(t)
	e.ch.SetDirectorySearch(nil)
	got := e.q(t, "u-anna", "anna@a.test", "dir")
	if len(got) != 0 {
		t.Fatalf("no directory configured, got %v", emailsOf(got))
	}
}

func TestGALSearchRateLimit(t *testing.T) {
	e := newGALDirEnv(t)
	e.ch.SetGALLimiter(mail.NewRateLimiter(3))

	// An empty query is answered before the budget is charged.
	for range 5 {
		if rr, _ := e.get(t, "u-anna", "anna@a.test", "q="); rr.Code != http.StatusOK {
			t.Fatalf("empty query: %d", rr.Code)
		}
	}
	for i := range 3 {
		if rr, _ := e.get(t, "u-anna", "anna@a.test", "q=lo"); rr.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i+1, rr.Code)
		}
	}
	rr, got := e.get(t, "u-anna", "anna@a.test", "q=lo")
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("over the budget: %d", rr.Code)
	}
	if secs, err := strconv.Atoi(rr.Header().Get("Retry-After")); err != nil || secs < 1 {
		t.Fatalf("Retry-After = %q", rr.Header().Get("Retry-After"))
	}
	if len(got) != 0 || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("body = %q", rr.Body.String())
	}
	// The share-form variant is charged to the same budget.
	if rr, _ := e.get(t, "u-anna", "anna@a.test", "q=lo&share=1"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("share=1 over the budget: %d", rr.Code)
	}
	// Another user has a budget of their own.
	if rr, _ := e.get(t, "u-bob", "bob@b.test", "q=dir"); rr.Code != http.StatusOK {
		t.Fatalf("another user: %d", rr.Code)
	}
}

func TestGALShareModeNeverOffersDirectoryEntries(t *testing.T) {
	e := newGALDirEnv(t)
	for _, h := range func() []galHit { _, g := e.get(t, "u-anna", "anna@a.test", "q=dir&share=1"); return g }() {
		t.Fatalf("share form offered %+v", h)
	}
}
