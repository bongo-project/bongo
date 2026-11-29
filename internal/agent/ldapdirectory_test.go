package agent

import (
	"crypto/tls"
	"net"
	"strconv"
	"testing"

	"github.com/go-ldap/ldap/v3"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
)

// The listener is wired to the real authenticator and the real directory
// source: a bind goes through LocalAuth, and a search shows the accounts of
// the bound user's domain except the ones the Directory book hides.
func TestAgentServesLDAPDirectory(t *testing.T) {
	cfg := config.Defaults()
	extra := isolatePortsExtra(t, cfg, 2)
	cfg.Server.Role = "dev"
	cfg.SMTP.Enabled = false
	cfg.POP3.Enabled = false
	cfg.IMAP.Enabled = false
	cfg.LDAPDirectory = &config.LDAPDirectoryConfig{Enabled: true, Port: extra[0], StartTLSPort: extra[1]}
	a := runWiringAgent(t, cfg, testLogger(), nil)
	if a.LDAPDirectory == nil {
		t.Fatal("the LDAP directory was not started")
	}

	const (
		annID = "11111111-1111-4111-8111-111111111111"
		offID = "22222222-2222-4222-8222-222222222222"
	)
	dirTestAccount(t, a.Store, annID, "ann@localhost", "Ann Local", false)
	dirTestAccount(t, a.Store, offID, "off@localhost", "Off Local", true)
	if _, err := auth.CreateUser(a, a.Metadata, "dave@other.test", "Dave Other", "dave-pass-1", false); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	uid, err := auth.CreateUser(a, a.Metadata, "phone@localhost", "Phone", "pass1234", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	appPW, _, err := a.AppPasswords.Create(uid, "phone")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.AppPasswords.Wait() })

	dial := func(t *testing.T) *ldap.Conn {
		t.Helper()
		c, err := ldap.DialURL("ldaps://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(extra[0])),
			ldap.DialWithTLSConfig(&tls.Config{InsecureSkipVerify: true})) // #nosec G402 -- loopback test, self-signed dev certificate
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	mails := func(c *ldap.Conn, base string) ([]string, error) {
		sr, err := c.Search(ldap.NewSearchRequest(base, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false, "(mail=*)", []string{"mail"}, nil))
		if err != nil {
			return nil, err
		}
		var out []string
		for _, e := range sr.Entries {
			out = append(out, e.GetAttributeValue("mail"))
		}
		return out, nil
	}

	c := dial(t)
	if err := c.Bind("admin@localhost", "admin"); err != nil {
		t.Fatalf("bind with the account password: %v", err)
	}
	got, err := mails(c, "dc=localhost")
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, m := range got {
		have[m] = true
	}
	for _, want := range []string{"admin@localhost", "ann@localhost", "phone@localhost"} {
		if !have[want] {
			t.Errorf("%s missing from %v", want, got)
		}
	}
	for _, hidden := range []string{"off@localhost", "dave@other.test"} {
		if have[hidden] {
			t.Errorf("%s leaked into %v", hidden, got)
		}
	}
	if _, err := mails(c, "dc=other,dc=test"); err == nil {
		t.Error("another domain's base DN answered")
	}

	// An app password binds, as for IMAP, and the account password of a user
	// on another domain sees only that domain.
	if err := dial(t).Bind("mail=phone@localhost,ou=people,dc=localhost", appPW); err != nil {
		t.Fatalf("bind with an app password: %v", err)
	}
	d := dial(t)
	if err := d.Bind("dave@other.test", "dave-pass-1"); err != nil {
		t.Fatalf("bind dave: %v", err)
	}
	if got, err := mails(d, "dc=other,dc=test"); err != nil || len(got) != 1 || got[0] != "dave@other.test" {
		t.Fatalf("other domain: %v %v", got, err)
	}

	if err := dial(t).Bind("admin@localhost", "wrong"); err == nil {
		t.Fatal("a wrong password bound")
	}
}

func TestLDAPDirectoryOffUnlessEnabled(t *testing.T) {
	cfg := config.Defaults()
	isolatePorts(t, cfg)
	cfg.Server.Role = "dev"
	cfg.SMTP.Enabled = false
	a := runWiringAgent(t, cfg, testLogger(), nil)
	if a.LDAPDirectory != nil {
		t.Fatal("LDAP directory started with no ldap_directory block")
	}
}
