package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLDAPDirectoryOffByDefault(t *testing.T) {
	for _, role := range []string{"dev", "server"} {
		c := Defaults()
		c.Server.Role = role
		if c.LDAPDirectoryEnabled() || c.LDAPDirectory != nil {
			t.Fatalf("%s: LDAP directory is on with no block", role)
		}
		if err := c.Validate(); err != nil && role == "dev" {
			t.Fatalf("dev default config: %v", err)
		}
		for _, id := range []string{ListenerLDAPS, ListenerLDAP} {
			if listenerByID(t, c.Listeners(), id).Enabled {
				t.Fatalf("%s: %s listener enabled with no block", role, id)
			}
		}
	}
}

func TestLDAPDirectoryValidate(t *testing.T) {
	tests := []struct {
		name    string
		role    string
		block   *LDAPDirectoryConfig
		wantErr string
	}{
		{"dev enabled with no port", "dev", &LDAPDirectoryConfig{Enabled: true}, ""},
		{"server enabled with defaults", "server", &LDAPDirectoryConfig{Enabled: true}, ""},
		{"disabled block with nonsense is ignored", "server", &LDAPDirectoryConfig{SizeLimit: -4}, ""},
		{"starttls only", "server", &LDAPDirectoryConfig{Enabled: true, Port: -1, StartTLSPort: 389}, ""},
		{"edge refused", "edge", &LDAPDirectoryConfig{Enabled: true}, "ldap_directory.enabled: only valid when role"},
		{"agent refused", "agent", &LDAPDirectoryConfig{Enabled: true}, "ldap_directory.enabled: only valid when role"},
		{"no port at all", "server", &LDAPDirectoryConfig{Enabled: true, Port: -1}, "needs ldap_directory.port or ldap_directory.starttls_port"},
		{"port out of range", "server", &LDAPDirectoryConfig{Enabled: true, Port: 70000}, "ldap_directory.port"},
		{"port below -1", "server", &LDAPDirectoryConfig{Enabled: true, Port: -2}, "ldap_directory.port"},
		{"starttls port out of range", "server", &LDAPDirectoryConfig{Enabled: true, StartTLSPort: 70000}, "ldap_directory.starttls_port"},
		{"ports equal", "server", &LDAPDirectoryConfig{Enabled: true, Port: 4000, StartTLSPort: 4000}, "also the LDAPS port"},
		{"size limit too big", "server", &LDAPDirectoryConfig{Enabled: true, SizeLimit: 1001}, "ldap_directory.size_limit"},
		{"size limit negative", "server", &LDAPDirectoryConfig{Enabled: true, SizeLimit: -1}, "ldap_directory.size_limit"},
		{"rate too big", "server", &LDAPDirectoryConfig{Enabled: true, RequestsPerSecond: 1001}, "ldap_directory.requests_per_second"},
		{"connections negative", "server", &LDAPDirectoryConfig{Enabled: true, MaxConnections: -1}, "ldap_directory.max_connections"},
		{"per-ip negative", "server", &LDAPDirectoryConfig{Enabled: true, MaxConnectionsPerIP: -1}, "ldap_directory.max_connections_per_ip"},
		{"idle timeout garbage", "server", &LDAPDirectoryConfig{Enabled: true, IdleTimeout: "soon"}, "ldap_directory.idle_timeout"},
		{"idle timeout zero", "server", &LDAPDirectoryConfig{Enabled: true, IdleTimeout: "0s"}, "ldap_directory.idle_timeout"},
		{"request timeout negative", "server", &LDAPDirectoryConfig{Enabled: true, RequestTimeout: "-5s"}, "ldap_directory.request_timeout"},
		{"clash with imaps", "server", &LDAPDirectoryConfig{Enabled: true, Port: 993}, "ldap_directory.port: 993 is also used by"},
		{"starttls clash with web", "server", &LDAPDirectoryConfig{Enabled: true, StartTLSPort: 443}, "ldap_directory.starttls_port: 443 is also used by"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := Defaults()
			c.Server.Role = tc.role
			c.Server.AdvertiseAddr = "127.0.0.1"
			if tc.role == "agent" {
				c.Server.Agents = []string{"smtp"}
				c.Server.Name = "agent-1"
				c.AgentServer = &AgentConfig{ServerAddress: "127.0.0.1:1", TLS: TLSConfig{CertFile: "a", KeyFile: "b", CAFile: "c"}}
			}
			c.LDAPDirectory = tc.block
			err := c.Validate()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestLDAPDirectoryPortsAndDefaults(t *testing.T) {
	l := &LDAPDirectoryConfig{Enabled: true}
	if p, s := l.ListenPorts(false); p != 636 || s != 0 {
		t.Errorf("prod defaults: %d %d", p, s)
	}
	if p, s := l.ListenPorts(true); p != 10636 || s != 0 {
		t.Errorf("dev defaults: %d %d", p, s)
	}
	explicit := &LDAPDirectoryConfig{Enabled: true, Port: 3636, StartTLSPort: 3389}
	if p, s := explicit.ListenPorts(true); p != 3636 || s != 3389 {
		t.Errorf("explicit in dev: %d %d", p, s)
	}
	if p, _ := (&LDAPDirectoryConfig{Port: -1}).ListenPorts(false); p != 0 {
		t.Errorf("-1 leaves LDAPS on: %d", p)
	}
	var nilBlock *LDAPDirectoryConfig
	if p, s := nilBlock.ListenPorts(false); p != 0 || s != 0 {
		t.Errorf("nil block: %d %d", p, s)
	}
	if l.SizeLimitOrDefault() != 100 || l.RequestRateOrDefault() != 10 ||
		l.IdleTimeoutDuration() != 5*time.Minute || l.RequestTimeoutDuration() != 10*time.Second {
		t.Errorf("defaults: %d %d %v %v", l.SizeLimitOrDefault(), l.RequestRateOrDefault(), l.IdleTimeoutDuration(), l.RequestTimeoutDuration())
	}
	set := &LDAPDirectoryConfig{SizeLimit: 7, RequestsPerSecond: 3, IdleTimeout: "30s", RequestTimeout: "2s"}
	if set.SizeLimitOrDefault() != 7 || set.RequestRateOrDefault() != 3 ||
		set.IdleTimeoutDuration() != 30*time.Second || set.RequestTimeoutDuration() != 2*time.Second {
		t.Errorf("set values not honoured")
	}
}

func TestLDAPDirectoryListeners(t *testing.T) {
	c := listenerConfig("server", func(c *Config) {
		c.LDAPDirectory = &LDAPDirectoryConfig{Enabled: true, StartTLSPort: 389}
	})
	ls := c.Listeners()
	ldaps, ldap := listenerByID(t, ls, ListenerLDAPS), listenerByID(t, ls, ListenerLDAP)
	if !ldaps.Enabled || ldaps.Port != 636 || ldaps.TLS != TLSImplicit || ldaps.CertSource != CertSelfSigned {
		t.Errorf("ldaps = %+v", ldaps)
	}
	if !ldap.Enabled || ldap.Port != 389 || ldap.TLS != TLSStartTLS {
		t.Errorf("ldap = %+v", ldap)
	}
	for _, key := range []string{"ldap_directory.enabled", "ldap_directory.port", "cluster.tls.cert_file", "server.role"} {
		found := false
		for _, k := range ldaps.Keys {
			found = found || k == key
		}
		if !found {
			t.Errorf("ldaps keys lack %q: %v", key, ldaps.Keys)
		}
	}
	for _, l := range append(ldaps.Keys, ldap.Keys...) {
		if cl, ok := ClassOf(l); !ok || cl != ClassRestart {
			t.Errorf("key %q is not restart class", l)
		}
	}

	// ACME wins over the cluster files, and an edge node has no listener.
	acme := listenerConfig("server", func(c *Config) {
		enableACME(c)
		c.LDAPDirectory = &LDAPDirectoryConfig{Enabled: true}
	})
	if l := listenerByID(t, acme.Listeners(), ListenerLDAPS); l.CertSource != CertACME {
		t.Errorf("ACME cert source = %q", l.CertSource)
	}
	edge := listenerConfig("edge", func(c *Config) { c.LDAPDirectory = &LDAPDirectoryConfig{Enabled: true} })
	if listenerByID(t, edge.Listeners(), ListenerLDAPS).Enabled {
		t.Error("edge node lists an enabled LDAP listener")
	}
}

func TestLDAPDirectoryDiffIsRestartClass(t *testing.T) {
	a, b := Defaults(), Defaults()
	b.LDAPDirectory = &LDAPDirectoryConfig{Enabled: true, SizeLimit: 5}
	hot, restart, _ := Diff(a, b)
	if len(hot) != 0 || len(restart) != 2 {
		t.Fatalf("hot %v restart %v", keys(hot), keys(restart))
	}
	for _, c := range restart {
		if c.Secret {
			t.Errorf("%s is flagged secret", c.Key)
		}
	}
}

func TestLDAPDirectoryFromFile(t *testing.T) {
	// The shipped prod config plus the block (HCL requires the other blocks).
	base, err := os.ReadFile(filepath.Join("..", "..", "deploy", "bongo.prod.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(base), "ldap_directory") {
		t.Skip("prod config already has an ldap_directory block")
	}
	block := "\nldap_directory {\n  enabled = true\n  starttls_port = 3389\n  port = -1\n  size_limit = 50\n  idle_timeout = \"2m\"\n}\n"
	path := filepath.Join(t.TempDir(), "bongo.hcl")
	if err := os.WriteFile(path, append(base, block...), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, keys, err := LoadFileWithKeys(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.LDAPDirectoryEnabled() || c.LDAPDirectory.StartTLSPort != 3389 || c.LDAPDirectory.Port != -1 || c.LDAPDirectory.SizeLimit != 50 {
		t.Fatalf("block not decoded: %+v", c.LDAPDirectory)
	}
	if p, s := c.LDAPDirectory.ListenPorts(false); p != 0 || s != 3389 {
		t.Fatalf("ports %d %d", p, s)
	}
	if !keys.Has("ldap_directory.size_limit") {
		t.Errorf("file keys lack ldap_directory.size_limit: %v", keys)
	}
	if got := Clone(c).LDAPDirectory; got == c.LDAPDirectory || *got != *c.LDAPDirectory {
		t.Error("Clone shares or loses the block")
	}
}
