package config

import (
	"slices"
	"testing"
)

func listenerByID(t *testing.T, ls []Listener, id string) Listener {
	t.Helper()
	for _, l := range ls {
		if l.ID == id {
			return l
		}
	}
	t.Fatalf("listener %q missing", id)
	return Listener{}
}

func listenerConfig(role string, mut func(*Config)) *Config {
	c := Defaults()
	c.Server.Role = role
	if mut != nil {
		mut(c)
	}
	return c
}

func enableACME(c *Config) {
	c.Web.TLS.ACME = &ACMEConfig{Enabled: true, Domains: []string{"mail.example.com"}}
}

func TestListeners(t *testing.T) {
	type want struct {
		enabled bool
		port    int
		tls     ListenerTLS
		cert    string
	}
	tests := []struct {
		name string
		cfg  *Config
		want map[string]want
	}{
		{
			name: "dev",
			cfg:  listenerConfig("dev", nil),
			want: map[string]want{
				ListenerSMTPMX:      {true, 2525, TLSNone, CertNone},
				ListenerSubmission:  {true, 2587, TLSNone, CertNone},
				ListenerSubmissions: {true, 2465, TLSImplicit, CertSelfSigned},
				ListenerIMAP:        {true, 1143, TLSStartTLS, CertSelfSigned},
				ListenerIMAPS:       {true, 1993, TLSImplicit, CertSelfSigned},
				ListenerPOP3:        {true, 1110, TLSStartTLS, CertSelfSigned},
				ListenerPOP3S:       {true, 1995, TLSImplicit, CertSelfSigned},
				ListenerWeb:         {true, 8080, TLSImplicit, CertSelfSigned},
				ListenerCalDAV:      {true, 8080, TLSImplicit, CertSelfSigned},
				ListenerCardDAV:     {true, 8080, TLSImplicit, CertSelfSigned},
			},
		},
		{
			name: "server with smtp, cluster and web certificates",
			cfg: listenerConfig("server", func(c *Config) {
				c.SMTP.TLS.CertFile, c.SMTP.TLS.KeyFile = "s.crt", "s.key"
				c.Cluster.TLS.CertFile, c.Cluster.TLS.KeyFile = "c.crt", "c.key"
				c.Web.TLS.CertFile, c.Web.TLS.KeyFile = "w.crt", "w.key"
			}),
			want: map[string]want{
				ListenerSMTPMX:      {true, 25, TLSStartTLS, CertFile},
				ListenerSubmission:  {true, 587, TLSStartTLS, CertFile},
				ListenerSubmissions: {true, 465, TLSImplicit, CertFile},
				ListenerIMAP:        {true, 143, TLSStartTLS, CertFile},
				ListenerIMAPS:       {true, 993, TLSImplicit, CertFile},
				ListenerPOP3S:       {true, 995, TLSImplicit, CertFile},
				ListenerWeb:         {true, 443, TLSImplicit, CertFile},
			},
		},
		{
			name: "server without certificates",
			cfg:  listenerConfig("server", nil),
			want: map[string]want{
				ListenerSMTPMX:      {true, 25, TLSNone, CertNone},
				ListenerSubmissions: {false, 465, TLSImplicit, CertNone},
				ListenerIMAP:        {true, 143, TLSStartTLS, CertSelfSigned},
				ListenerWeb:         {true, 443, TLSImplicit, CertSelfSigned},
			},
		},
		{
			name: "server with ACME",
			cfg:  listenerConfig("server", enableACME),
			want: map[string]want{
				ListenerSMTPMX:      {true, 25, TLSStartTLS, CertACME},
				ListenerSubmissions: {true, 465, TLSImplicit, CertACME},
				ListenerIMAP:        {true, 143, TLSStartTLS, CertACME},
				ListenerPOP3S:       {true, 995, TLSImplicit, CertACME},
				ListenerWeb:         {true, 443, TLSImplicit, CertACME},
				ListenerCalDAV:      {true, 443, TLSImplicit, CertACME},
			},
		},
		{
			name: "ACME wins over cluster certificate for IMAP",
			cfg: listenerConfig("server", func(c *Config) {
				enableACME(c)
				c.Cluster.TLS.CertFile, c.Cluster.TLS.KeyFile = "c.crt", "c.key"
			}),
			want: map[string]want{ListenerIMAP: {true, 143, TLSStartTLS, CertACME}},
		},
		{
			name: "edge has no mail listeners",
			cfg:  listenerConfig("edge", nil),
			want: map[string]want{
				ListenerSMTPMX:      {false, 25, TLSNone, CertNone},
				ListenerSubmissions: {false, 465, TLSImplicit, CertNone},
				ListenerIMAP:        {false, 143, TLSStartTLS, CertSelfSigned},
				ListenerPOP3:        {false, 110, TLSStartTLS, CertSelfSigned},
				ListenerWeb:         {true, 443, TLSImplicit, CertSelfSigned},
			},
		},
		{
			name: "plain http behind a TLS proxy",
			cfg: listenerConfig("server", func(c *Config) {
				c.Web.PlainHTTP, c.Web.BehindTLSProxy = true, true
			}),
			want: map[string]want{
				ListenerWeb:     {true, 443, TLSNone, CertProxy},
				ListenerCardDAV: {true, 443, TLSNone, CertProxy},
			},
		},
		{
			name: "behind a TLS proxy without a certificate",
			cfg:  listenerConfig("server", func(c *Config) { c.Web.BehindTLSProxy = true }),
			want: map[string]want{ListenerWeb: {true, 443, TLSNone, CertProxy}},
		},
		{
			name: "behind a TLS proxy that speaks TLS to us",
			cfg: listenerConfig("server", func(c *Config) {
				c.Web.BehindTLSProxy = true
				c.Web.TLS.CertFile, c.Web.TLS.KeyFile = "w.crt", "w.key"
			}),
			want: map[string]want{ListenerWeb: {true, 443, TLSImplicit, CertFile}},
		},
		{
			name: "plain http without a proxy",
			cfg:  listenerConfig("server", func(c *Config) { c.Web.PlainHTTP = true }),
			want: map[string]want{ListenerWeb: {true, 443, TLSNone, CertNone}},
		},
		{
			name: "plain http beats ACME",
			cfg: listenerConfig("server", func(c *Config) {
				enableACME(c)
				c.Web.PlainHTTP = true
			}),
			want: map[string]want{ListenerWeb: {true, 443, TLSNone, CertNone}},
		},
		{
			name: "smtp disabled",
			cfg:  listenerConfig("server", func(c *Config) { c.SMTP.Enabled = false }),
			want: map[string]want{
				ListenerSMTPMX:      {false, 25, TLSNone, CertNone},
				ListenerSubmission:  {false, 587, TLSNone, CertNone},
				ListenerSubmissions: {false, 465, TLSImplicit, CertNone},
				ListenerIMAP:        {true, 143, TLSStartTLS, CertSelfSigned},
			},
		},
		{
			name: "submissions port 0",
			cfg: listenerConfig("server", func(c *Config) {
				enableACME(c)
				c.SMTP.SubmissionsPort = 0
			}),
			want: map[string]want{
				ListenerSubmissions: {false, 0, TLSImplicit, CertACME},
				ListenerSMTPMX:      {true, 25, TLSStartTLS, CertACME},
			},
		},
		{
			name: "imap disabled",
			cfg:  listenerConfig("server", func(c *Config) { c.IMAP.Enabled = false }),
			want: map[string]want{
				ListenerIMAP:  {false, 143, TLSStartTLS, CertSelfSigned},
				ListenerIMAPS: {false, 993, TLSImplicit, CertSelfSigned},
				ListenerPOP3:  {true, 110, TLSStartTLS, CertSelfSigned},
			},
		},
		{
			name: "explicit dev ports are honoured",
			cfg:  listenerConfig("dev", func(c *Config) { c.Web.Port = 9000 }),
			want: map[string]want{ListenerWeb: {true, 9000, TLSImplicit, CertSelfSigned}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ls := tt.cfg.Listeners()
			if len(ls) != 12 {
				t.Fatalf("got %d listeners, want 12", len(ls))
			}
			for id, w := range tt.want {
				l := listenerByID(t, ls, id)
				got := want{l.Enabled, l.Port, l.TLS, l.CertSource}
				if got != w {
					t.Errorf("%s = %+v, want %+v", id, got, w)
				}
			}
		})
	}
}

func TestListenersWebSharing(t *testing.T) {
	ls := Defaults().Listeners()
	web := listenerByID(t, ls, ListenerWeb)
	for _, id := range []string{ListenerCalDAV, ListenerCardDAV} {
		l := listenerByID(t, ls, id)
		if !l.OnWeb || l.Port != web.Port || l.Addr != web.Addr {
			t.Errorf("%s does not share the web listener: %+v", id, l)
		}
	}
	if web.OnWeb {
		t.Error("web itself is marked OnWeb")
	}
}

func TestListenerHostPort(t *testing.T) {
	tests := []struct {
		l    Listener
		want string
	}{
		{Listener{Addr: "10.0.0.1", Port: 25}, "10.0.0.1:25"},
		{Listener{Addr: "", Port: 25}, ":25"},
		{Listener{Addr: "::1", Port: 25}, "[::1]:25"},
		{Listener{Addr: "10.0.0.1", Port: 0}, ""},
	}
	for _, tt := range tests {
		if got := tt.l.HostPort(); got != tt.want {
			t.Errorf("HostPort(%+v) = %q, want %q", tt.l, got, tt.want)
		}
	}
}

func TestListenerKeysAreRestartClass(t *testing.T) {
	for _, role := range []string{"server", "dev", "edge", "agent"} {
		for _, l := range listenerConfig(role, nil).Listeners() {
			if len(l.Keys) == 0 {
				t.Errorf("%s/%s: no keys", role, l.ID)
			}
			for _, k := range l.Keys {
				class, ok := ClassOf(k)
				if !ok || class != ClassRestart {
					t.Errorf("%s/%s: key %q is %v (known %v), want restart", role, l.ID, k, class, ok)
				}
			}
		}
	}
}

// Every enabled listener's port must be one Validate checks, under the key
// that names it, so the page cannot disagree with the port-collision rules.
func TestListenersMatchEnabledListenerPorts(t *testing.T) {
	keyFor := map[string]string{
		ListenerSMTPMX:      "smtp.port",
		ListenerSubmission:  "smtp.submission_port",
		ListenerSubmissions: "smtp.submissions_port",
		ListenerIMAP:        "imap.port",
		ListenerIMAPS:       "imap.port_tls",
		ListenerPOP3:        "pop3.port",
		ListenerPOP3S:       "pop3.port_tls",
		ListenerWeb:         "web.port",
	}
	tests := []struct {
		name string
		cfg  *Config
	}{
		{"dev", listenerConfig("dev", nil)},
		{"server with certs", listenerConfig("server", func(c *Config) {
			c.SMTP.TLS.CertFile, c.SMTP.TLS.KeyFile = "s.crt", "s.key"
		})},
		{"server with ACME", listenerConfig("server", enableACME)},
		{"edge", listenerConfig("edge", nil)},
		{"smtp disabled", listenerConfig("server", func(c *Config) { c.SMTP.Enabled = false })},
		{"submissions port 0", listenerConfig("server", func(c *Config) { c.SMTP.SubmissionsPort = 0 })},
		{"submissions without a certificate", listenerConfig("server", nil)},
		{"pop3 disabled", listenerConfig("server", func(c *Config) { c.POP3.Enabled = false })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ports, err := tt.cfg.enabledListenerPorts()
			if err != nil {
				t.Fatal(err)
			}
			have := map[string]int{}
			for _, p := range ports {
				have[p.key] = p.port
			}
			for _, l := range tt.cfg.Listeners() {
				key, ok := keyFor[l.ID]
				if !ok {
					continue
				}
				port, present := have[key]
				if l.Enabled != present {
					t.Errorf("%s: Enabled=%v but present in enabledListenerPorts=%v", l.ID, l.Enabled, present)
					continue
				}
				if l.Enabled && port != l.Port {
					t.Errorf("%s: port %d, enabledListenerPorts has %d", l.ID, l.Port, port)
				}
			}
		})
	}
}

func TestListenerIDsOrder(t *testing.T) {
	var ids []string
	for _, l := range Defaults().Listeners() {
		ids = append(ids, l.ID)
	}
	want := []string{ListenerSMTPMX, ListenerSubmission, ListenerSubmissions, ListenerIMAP, ListenerIMAPS,
		ListenerPOP3, ListenerPOP3S, ListenerLDAPS, ListenerLDAP, ListenerWeb, ListenerCalDAV, ListenerCardDAV}
	if !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
}

func TestValidateWebTLSPair(t *testing.T) {
	for _, tt := range []struct {
		cert, key string
		plain, ok bool
	}{
		{"", "", false, true},
		{"w.crt", "w.key", false, true},
		{"w.crt", "", false, false},
		{"", "w.key", false, false},
		{"w.crt", "", true, true},
	} {
		c := listenerConfig("server", func(c *Config) { c.Server.AdvertiseAddr = "127.0.0.1" })
		c.Web.TLS.CertFile, c.Web.TLS.KeyFile, c.Web.PlainHTTP = tt.cert, tt.key, tt.plain
		if err := c.Validate(); (err == nil) != tt.ok {
			t.Errorf("cert %q, key %q, plain %v: %v, want accepted: %v", tt.cert, tt.key, tt.plain, err, tt.ok)
		}
	}
}
