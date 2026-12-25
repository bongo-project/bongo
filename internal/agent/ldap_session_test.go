package agent

import (
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/ldapauth"
	"github.com/bongo-project/bongo/internal/ldapauth/ldaptest"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	agentSvcDN   = "cn=svc,dc=example,dc=com"
	agentUserDN  = "uid=eve,ou=people,dc=example,dc=com"
	agentGroupDN = "cn=admins,ou=groups,dc=example,dc=com"
)

func ldapSessionEntries(inGroup bool) []ldaptest.Entry {
	members := []string{"uid=nobody"}
	if inGroup {
		members = []string{agentUserDN}
	}
	return []ldaptest.Entry{
		{DN: agentSvcDN, Password: "svc-pw"},
		{DN: agentUserDN, Password: "eve-pw", Attrs: map[string][]string{
			"mail": {"eve@example.com"}, "objectClass": {"person"},
		}},
		{DN: agentGroupDN, Attrs: map[string][]string{"member": members}},
	}
}

// newLDAPSessionAgent is an Agent whose authenticator talks to the fake
// directory, with a directory account stored for eve.
func newLDAPSessionAgent(t *testing.T, adminGroup bool) (*Agent, *ldaptest.Server, *time.Time) {
	t.Helper()
	a, ps := newSessionTestAgent(t)
	mm, err := store.NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mm.Close() })

	srv := ldaptest.New(t, ldapSessionEntries(true))
	cfg := config.LDAPConfig{
		URL: srv.URL, CAFile: srv.CAFile, BindDN: agentSvcDN, BindPassword: "svc-pw",
		UserBase: "ou=people,dc=example,dc=com",
	}
	if adminGroup {
		cfg.AdminGroup = agentGroupDN
	}
	dir, err := ldapauth.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	dir.SetClock(func() time.Time { return clock })
	a.Auth = auth.NewLocalAuth(ps, mm)
	a.Auth.SetDirectory(dir, nil)

	data, err := proto.Marshal(&bongov1.UserProfile{
		Email: "eve@example.com", AuthSource: auth.AuthSourceLDAP, IsAdmin: true, PasswordHash: []byte("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Set([]byte("/user/eve/profile"), data); err != nil {
		t.Fatal(err)
	}
	return a, srv, &clock
}

func ldapSessionHandlers(a *Agent) (user, admin http.Handler, ran *bool) {
	ran = new(bool)
	leaf := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { *ran = true })
	user = middleware.RequireAuth(sessionTestSecret, a.userSessionState)(leaf)
	admin = middleware.RequireAuth(sessionTestSecret, a.userSessionState)(middleware.RequireAdmin(sessionTestSecret)(leaf))
	return user, admin, ran
}

func TestSessionOfRemovedDirectoryUserIsRevoked(t *testing.T) {
	a, srv, clock := newLDAPSessionAgent(t, false)
	user, _, ran := ldapSessionHandlers(a)
	c := middleware.CreateSessionCookie(sessionTestSecret, "eve", "eve@example.com", false, false, false, "")

	if rr := serveSession(user, c); rr.Code != http.StatusOK || !*ran {
		t.Fatalf("live directory user: %d ran=%v", rr.Code, *ran)
	}
	// Removed in the directory: still served from the cache inside the TTL,
	// revoked after it.
	srv.SetEntries(ldapSessionEntries(true)[:1])
	*clock = clock.Add(ldapauth.CacheTTL - time.Second)
	*ran = false
	if rr := serveSession(user, c); rr.Code != http.StatusOK || !*ran {
		t.Fatalf("inside the ttl: %d ran=%v", rr.Code, *ran)
	}
	*clock = clock.Add(2 * time.Second)
	*ran = false
	assertRevoked(t, serveSession(user, c), *ran)
}

func TestAdminRightOfDirectoryUserFollowsTheGroup(t *testing.T) {
	a, srv, clock := newLDAPSessionAgent(t, true)
	_, admin, ran := ldapSessionHandlers(a)
	c := middleware.CreateSessionCookie(sessionTestSecret, "eve", "eve@example.com", false, true, false, "")

	if rr := serveSession(admin, c); rr.Code != http.StatusOK || !*ran {
		t.Fatalf("group member: %d ran=%v", rr.Code, *ran)
	}
	// Removed from the group with no write to the profile: refused once the
	// cached state expires.
	srv.SetEntries(ldapSessionEntries(false))
	*clock = clock.Add(ldapauth.CacheTTL + time.Second)
	*ran = false
	if rr := serveSession(admin, c); *ran || rr.Code == http.StatusOK {
		t.Fatalf("a user removed from the admin group still reached admin: %d", rr.Code)
	}
}

func TestUnknownDirectoryStateKeepsSessionWithoutAdmin(t *testing.T) {
	a, srv, clock := newLDAPSessionAgent(t, true)
	user, admin, ran := ldapSessionHandlers(a)
	c := middleware.CreateSessionCookie(sessionTestSecret, "eve", "eve@example.com", false, true, false, "")
	_ = serveSession(user, c) // fill the cache

	srv.Close()
	*clock = clock.Add(ldapauth.CacheTTL + time.Second)
	*ran = false
	if rr := serveSession(user, c); rr.Code != http.StatusOK || !*ran {
		t.Fatalf("session must survive a directory outage: %d", rr.Code)
	}
	*ran = false
	if rr := serveSession(admin, c); *ran || rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("admin rights with an unknown directory state: %d ran=%v, want 503", rr.Code, *ran)
	}
	if st := sessionStateWithDirectory(a.Store.Get, nil, "eve", nil); !st.Found || st.IsAdmin || !st.AdminUnknown {
		t.Errorf("no directory wired: %+v, want the profile's state without the admin right", st)
	}
}

// The local record is known when the directory is not: what it says binds.
func TestUnknownDirectoryStateStillAppliesTheProfile(t *testing.T) {
	for name, change := range map[string]func(p *bongov1.UserProfile){
		"disabled":      func(p *bongov1.UserProfile) { p.Disabled = true },
		"epoch changed": func(p *bongov1.UserProfile) { p.SessionGeneration++ },
		"web off":       func(p *bongov1.UserProfile) { p.DisabledFeatures = []string{store.FeatureWeb} },
	} {
		t.Run(name, func(t *testing.T) {
			a, srv, clock := newLDAPSessionAgent(t, true)
			user, _, ran := ldapSessionHandlers(a)
			epoch := a.userSessionState("eve").Epoch
			c := middleware.CreateSessionCookie(sessionTestSecret, "eve", "eve@example.com", false, false, false, epoch)
			srv.Close()
			*clock = clock.Add(ldapauth.CacheTTL + time.Second)
			if rr := serveSession(user, c); rr.Code != http.StatusOK || !*ran {
				t.Fatalf("before the change: %d ran=%v", rr.Code, *ran)
			}

			key := []byte("/user/eve/profile")
			raw, err := a.Store.Get(key)
			if err != nil {
				t.Fatal(err)
			}
			var p bongov1.UserProfile
			if err := proto.Unmarshal(raw, &p); err != nil {
				t.Fatal(err)
			}
			change(&p)
			if raw, err = proto.Marshal(&p); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.Set(key, raw); err != nil {
				t.Fatal(err)
			}
			*ran = false
			assertRevoked(t, serveSession(user, c), *ran)
		})
	}
}

func TestSessionOfDirectoryAccountWithoutDirectoryHasNoAdmin(t *testing.T) {
	a, _, _ := newLDAPSessionAgent(t, true)
	a.Auth.SetDirectory(nil, nil)
	_, admin, ran := ldapSessionHandlers(a)
	c := middleware.CreateSessionCookie(sessionTestSecret, "eve", "eve@example.com", false, true, false, "")
	if rr := serveSession(admin, c); *ran || rr.Code == http.StatusOK {
		t.Fatalf("directory account on a node with no directory reached admin: %d", rr.Code)
	}
}

func TestWireDirectory(t *testing.T) {
	srv := ldaptest.New(t, ldapSessionEntries(true))
	a, ps := newSessionTestAgent(t)
	mm, err := store.NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mm.Close() })
	a.Auth = auth.NewLocalAuth(ps, mm)

	a.Config = config.Defaults()
	if err := a.wireDirectory(a.logger); err != nil || a.Auth.HasDirectory() {
		t.Fatalf("no auth block: err=%v has=%v", err, a.Auth.HasDirectory())
	}
	a.Config.Auth = &config.AuthConfig{LDAP: &config.LDAPConfig{
		URL: srv.URL, CAFile: srv.CAFile, BindDN: agentSvcDN, BindPassword: "svc-pw",
		UserBase: "ou=people,dc=example,dc=com", AdminGroup: agentGroupDN,
	}}
	if err := a.wireDirectory(a.logger); err != nil || !a.Auth.HasDirectory() || !a.Auth.AdminManagedByDirectory() {
		t.Fatalf("with a block: err=%v has=%v", err, a.Auth.HasDirectory())
	}
	a.Config.Auth.LDAP.CAFile = "/nonexistent/ca.pem"
	if err := a.wireDirectory(a.logger); err == nil {
		t.Fatal("an unreadable ca_file must fail startup")
	}
}
