package config

import (
	"os"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

const ldapSecret = "bind-secret-do-not-log"

func ldapCfg(mod func(*LDAPConfig)) *Config {
	c := Defaults()
	l := &LDAPConfig{
		URL:          "ldaps://ldap.example.com",
		BindDN:       "cn=svc,dc=example,dc=com",
		BindPassword: ldapSecret,
		UserBase:     "ou=people,dc=example,dc=com",
	}
	if mod != nil {
		mod(l)
	}
	c.Auth = &AuthConfig{LDAP: l}
	return c
}

func TestLDAPOffByDefault(t *testing.T) {
	c := Defaults()
	if c.Auth != nil || c.LDAPEnabled() {
		t.Fatalf("defaults enable the directory: %+v", c.Auth)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("dev defaults must validate with no directory: %v", err)
	}
}

func TestLDAPDefaults(t *testing.T) {
	l := ldapCfg(nil).Auth.LDAP.WithDefaults()
	if l.UserFilter != "(objectClass=person)" || l.MailAttribute != "mail" || l.DisplayNameAttribute != "displayName" ||
		l.GroupMemberAttribute != "member" || l.AutoProvision {
		t.Fatalf("defaults = %+v", l)
	}
	connect, request := l.Timeouts()
	if connect.Seconds() != 5 || request.Seconds() != 10 {
		t.Fatalf("timeouts = %v %v", connect, request)
	}
}

func TestLDAPValidation(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(*LDAPConfig)
		role    string
		wantErr string
	}{
		{name: "ldaps ok"},
		{name: "ldap with starttls ok", mod: func(l *LDAPConfig) { l.URL = "ldap://ldap.example.com:389" }},
		{name: "all keys ok", mod: func(l *LDAPConfig) {
			l.UserFilter = "(&(objectClass=user)(!(userAccountControl:1.2.840.113556.1.4.803:=2)))"
			l.MailAttribute = "userPrincipalName"
			l.AdminGroup = "cn=admins,ou=groups,dc=example,dc=com"
			l.ConnectTimeout, l.RequestTimeout = "2s", "30s"
			l.AutoProvision = true
		}},
		{name: "http url", mod: func(l *LDAPConfig) { l.URL = "http://ldap.example.com" }, wantErr: "auth.ldap.url"},
		{name: "no scheme", mod: func(l *LDAPConfig) { l.URL = "ldap.example.com" }, wantErr: "auth.ldap.url"},
		{name: "url with path", mod: func(l *LDAPConfig) { l.URL = "ldaps://ldap.example.com/dc=x" }, wantErr: "auth.ldap.url"},
		{name: "url with user info", mod: func(l *LDAPConfig) { l.URL = "ldaps://u:p@ldap.example.com" }, wantErr: "auth.ldap.url"},
		{name: "empty url", mod: func(l *LDAPConfig) { l.URL = "" }, wantErr: "auth.ldap.url"},
		{name: "missing bind_dn", mod: func(l *LDAPConfig) { l.BindDN = "" }, wantErr: "auth.ldap.bind_dn"},
		{name: "bad bind_dn", mod: func(l *LDAPConfig) { l.BindDN = "not a dn" }, wantErr: "auth.ldap.bind_dn"},
		{name: "missing bind_password", mod: func(l *LDAPConfig) { l.BindPassword = "" }, wantErr: "auth.ldap.bind_password"},
		{name: "missing user_base", mod: func(l *LDAPConfig) { l.UserBase = "" }, wantErr: "auth.ldap.user_base"},
		{name: "bad user_base", mod: func(l *LDAPConfig) { l.UserBase = "nonsense" }, wantErr: "auth.ldap.user_base"},
		{name: "bad filter", mod: func(l *LDAPConfig) { l.UserFilter = "(uid=*" }, wantErr: "auth.ldap.user_filter"},
		{name: "bad mail attribute", mod: func(l *LDAPConfig) { l.MailAttribute = "mail)(uid=*" }, wantErr: "auth.ldap.mail_attribute"},
		{name: "bad display attribute", mod: func(l *LDAPConfig) { l.DisplayNameAttribute = "1name" }, wantErr: "auth.ldap.display_name_attribute"},
		{name: "bad member attribute", mod: func(l *LDAPConfig) { l.GroupMemberAttribute = "a b" }, wantErr: "auth.ldap.group_member_attribute"},
		{name: "bad admin_group", mod: func(l *LDAPConfig) { l.AdminGroup = "admins" }, wantErr: "auth.ldap.admin_group"},
		{name: "timeout too short", mod: func(l *LDAPConfig) { l.ConnectTimeout = "500ms" }, wantErr: "auth.ldap.connect_timeout"},
		{name: "timeout too long", mod: func(l *LDAPConfig) { l.RequestTimeout = "2m" }, wantErr: "auth.ldap.request_timeout"},
		{name: "timeout not a duration", mod: func(l *LDAPConfig) { l.RequestTimeout = "soon" }, wantErr: "auth.ldap.request_timeout"},
		{name: "auto_provision on agent", role: "agent", mod: func(l *LDAPConfig) { l.AutoProvision = true }, wantErr: "auth.ldap.auto_provision"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ldapCfg(tt.mod)
			if tt.role != "" {
				c.Server.Role = tt.role
			}
			err := c.validateAuth()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateAuth: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			for _, secret := range []string{ldapSecret, c.Auth.LDAP.URL, c.Auth.LDAP.UserFilter, c.Auth.LDAP.UserBase} {
				if secret != "" && strings.Contains(err.Error(), secret) {
					t.Fatalf("error repeats a configured value %q: %v", secret, err)
				}
			}
		})
	}
}

func TestLDAPValidateIsPartOfConfigValidate(t *testing.T) {
	c := ldapCfg(func(l *LDAPConfig) { l.URL = "http://x" })
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "auth.ldap.url") {
		t.Fatalf("Validate = %v", err)
	}
}

func TestLDAPKeysAreRestartAndPasswordIsSecret(t *testing.T) {
	old := Defaults()
	nu := ldapCfg(func(l *LDAPConfig) {
		l.ConnectTimeout = "3s"
		l.AutoProvision = true
		l.AdminGroup = "cn=a,dc=x"
		l.CAFile = "/etc/ca.pem"
	})
	hot, restart, _ := Diff(old, nu)
	for _, k := range hot {
		if strings.HasPrefix(k.Key, "auth.") {
			t.Errorf("%s is hot, want restart", k.Key)
		}
	}
	seen := map[string]bool{}
	for _, k := range restart {
		seen[k.Key] = true
		if k.Key == "auth.ldap.bind_password" && !k.Secret {
			t.Error("bind_password is not marked secret")
		}
		if k.Key != "auth.ldap.bind_password" && strings.HasPrefix(k.Key, "auth.") && k.Secret {
			t.Errorf("%s marked secret", k.Key)
		}
	}
	for _, key := range []string{"auth.ldap.url", "auth.ldap.bind_password", "auth.ldap.auto_provision", "auth.ldap.admin_group", "auth.ldap.ca_file"} {
		if !seen[key] {
			t.Errorf("%s change not reported as restart", key)
		}
	}
}

func TestLDAPPasswordFromEnvironment(t *testing.T) {
	v := viper.New()
	v.Set("auth.ldap.bind_password", "from-env")
	with := ldapCfg(func(l *LDAPConfig) { l.BindPassword = "from-file" })
	ApplyOverrides(v, with, nil)
	if with.Auth.LDAP.BindPassword != "from-env" {
		t.Fatalf("env did not override: %q", with.Auth.LDAP.BindPassword)
	}
	// With no auth block the environment alone never switches the directory on.
	without := Defaults()
	ApplyOverrides(v, without, nil)
	if without.Auth != nil {
		t.Fatal("the environment created an auth block")
	}
}

func TestLDAPLoadsFromHCL(t *testing.T) {
	path := t.TempDir() + "/c.hcl"
	src := strings.Replace(ldapHCLBase, "%s", "", 1) + `
auth {
  ldap {
    url           = "ldaps://ldap.example.com"
    bind_dn       = "cn=svc,dc=example,dc=com"
    bind_password = "` + ldapSecret + `"
    user_base     = "ou=people,dc=example,dc=com"
    auto_provision = true
  }
}
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFromFile(path)
	if err != nil {
		t.Fatalf("LoadFromFile: %v", err)
	}
	if !cfg.LDAPEnabled() || !cfg.Auth.LDAP.AutoProvision || cfg.Auth.LDAP.URL != "ldaps://ldap.example.com" {
		t.Fatalf("loaded = %+v", cfg.Auth)
	}
	// A file without the block still loads.
	path2 := t.TempDir() + "/c2.hcl"
	if err := os.WriteFile(path2, []byte(strings.Replace(ldapHCLBase, "%s", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := LoadFromFile(path2)
	if err != nil || cfg2.LDAPEnabled() {
		t.Fatalf("no block: %v %+v", err, cfg2.Auth)
	}
}

func TestLDAPConfigCloneIsDeep(t *testing.T) {
	c := ldapCfg(nil)
	cl := Clone(c)
	cl.Auth.LDAP.BindPassword = "changed"
	if c.Auth.LDAP.BindPassword != ldapSecret {
		t.Fatal("clone shares the LDAP block")
	}
}

const ldapHCLBase = `
server {
  role = "dev"
}
cluster {
  raft {}
  gossip {}
  tls {}
}
smtp {
  tls {}
  limits {}
  relay {}
  dkim {}
  %s
}
imap {}
pop3 {}
web {
  tls {}
}
caldav {}
antispam {
  builtin {
    enabled = true
  }
  rspamd {
    enabled = false
  }
}
antivirus {
  clamav {}
}
pipeline {}
telemetry {
  prometheus {}
  log {}
}
storage {
  pebble {}
}
`
