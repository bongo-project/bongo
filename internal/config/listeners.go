package config

import (
	"errors"
	"net"
	"strconv"
)

// Listener IDs, in display order.
const (
	ListenerSMTPMX      = "smtp_mx"
	ListenerSubmission  = "submission"
	ListenerSubmissions = "submissions"
	ListenerIMAP        = "imap"
	ListenerIMAPS       = "imaps"
	ListenerPOP3        = "pop3"
	ListenerPOP3S       = "pop3s"
	ListenerLDAPS       = "ldaps"
	ListenerLDAP        = "ldap"
	ListenerWeb         = "web"
	ListenerCalDAV      = "caldav"
	ListenerCardDAV     = "carddav"
)

// ListenerTLS is how a listener secures its connections.
type ListenerTLS string

const (
	TLSNone     ListenerTLS = "none"
	TLSStartTLS ListenerTLS = "starttls"
	TLSImplicit ListenerTLS = "implicit"
)

// Certificate sources a listener can serve from.
const (
	CertNone       = "none"
	CertACME       = "acme"
	CertFile       = "file"
	CertSelfSigned = "self_signed"
	CertProxy      = "proxy"
)

// Listener describes one protocol listener as the running server treats it.
type Listener struct {
	ID      string
	Enabled bool
	// Addr is the bind address; empty means every address.
	Addr string
	Port int
	TLS  ListenerTLS
	// CertSource says where the certificate comes from (Cert* constants).
	CertSource string
	// OnWeb is set for CalDAV and CardDAV, which have no listener of their
	// own and share the web address and port.
	OnWeb bool
	// Keys are the restart-class config keys a change to which needs a
	// restart for this listener. The mapping is coarse on purpose: a key
	// shared by several listeners (server.role, the ACME block, a protocol's
	// proxy_protocol) appears on each of them. Every entry is ClassRestart.
	Keys []string
}

// HostPort returns the bind address and port as host:port, or "" when the
// listener has no port. An unset bind address yields ":port".
func (l Listener) HostPort() string {
	if l.Port == 0 {
		return ""
	}
	return net.JoinHostPort(l.Addr, strconv.Itoa(l.Port))
}

// WebCertSource says where the certificate of the web listener comes from.
// CertNone and CertProxy mean that it speaks plain HTTP, which happens only
// when web.plain_http or web.behind_tls_proxy asks for it. Without a
// certificate the listener makes its own, as IMAP and POP3 do, so a missing
// setting never sends passwords in the clear.
func (c *Config) WebCertSource() string {
	switch {
	case c.Web.PlainHTTP && c.Web.BehindTLSProxy:
		return CertProxy
	case c.Web.PlainHTTP:
		return CertNone
	case c.Web.TLS.ACMEEnabled():
		return CertACME
	case c.Web.TLS.CertFile != "" && c.Web.TLS.KeyFile != "":
		return CertFile
	case c.Web.BehindTLSProxy:
		return CertProxy
	}
	return CertSelfSigned
}

// WebServesTLS reports whether the web listener itself speaks HTTPS.
func (c *Config) WebServesTLS() bool {
	src := c.WebCertSource()
	return src != CertNone && src != CertProxy
}

// validateWebTLS refuses half a certificate pair: it is a mistake, and the
// listener would otherwise start as if neither key had been set.
func (c *Config) validateWebTLS() error {
	if c.Web.PlainHTTP || (c.Web.TLS.CertFile == "") == (c.Web.TLS.KeyFile == "") {
		return nil
	}
	return errors.New("web.tls: cert_file and key_file must be set together")
}

// Listeners describes every protocol listener of this node, for the admin
// overview. It builds on the same port helpers the runtime and Validate use,
// so dev substitutions are not duplicated. Enabled follows the runtime: mail
// listeners need the server or dev role (an edge node starts no Raft and so
// no mail listeners) and their enabled flag; the web listener always runs;
// CalDAV and CardDAV are paths on the web listener, and caldav.enabled is a
// no-op key.
func (c *Config) Listeners() []Listener {
	dev := c.Server.Role == "dev"
	mailNode := c.Server.Role == "server" || dev
	acme := c.Web.TLS.ACMEEnabled()
	smtpFiles := c.SMTP.TLS.CertFile != "" && c.SMTP.TLS.KeyFile != ""
	clusterFiles := c.Cluster.TLS.CertFile != "" && c.Cluster.TLS.KeyFile != ""

	base := []string{"server.role", "server.bind_addr",
		"web.tls.acme.enabled", "web.tls.acme.email", "web.tls.acme.domains", "web.tls.acme.directory_url"}
	with := func(extra ...string) []string {
		return append(append([]string(nil), base...), extra...)
	}
	smtpKeys := func(port string) []string {
		return with("smtp.enabled", port, "smtp.proxy_protocol", "smtp.tls.cert_file", "smtp.tls.key_file", "smtp.hostname")
	}
	mailKeys := func(proto, port string) []string {
		return with(proto+".enabled", proto+"."+port, proto+".proxy_protocol", "cluster.tls.cert_file", "cluster.tls.key_file")
	}

	mx, sub := c.SMTP.ListenPorts(dev)
	subs := c.SMTP.SubmissionsListenPort(dev)
	smtpOn := mailNode && c.SMTP.Enabled

	smtpTLS, smtpCert := TLSNone, CertNone
	switch {
	case acme:
		smtpTLS, smtpCert = TLSStartTLS, CertACME
	case smtpFiles:
		smtpTLS, smtpCert = TLSStartTLS, CertFile
	}
	subsCert := CertNone
	switch {
	case acme:
		subsCert = CertACME
	case smtpFiles:
		subsCert = CertFile
	case dev:
		subsCert = CertSelfSigned
	}

	mailCert := CertSelfSigned
	switch {
	case acme:
		mailCert = CertACME
	case clusterFiles && !dev:
		mailCert = CertFile
	}
	imapPlain, imapTLS := c.IMAP.ListenPorts(dev)
	pop3Plain, pop3TLS := c.POP3.ListenPorts(dev)
	imapOn := mailNode && c.IMAP.Enabled
	pop3On := mailNode && c.POP3.Enabled

	ldapOn := mailNode && c.LDAPDirectoryEnabled()
	ldapsPort, ldapStartTLSPort := c.LDAPDirectory.ListenPorts(dev)
	ldapKeys := func(port string) []string {
		return with("ldap_directory.enabled", "ldap_directory."+port, "cluster.tls.cert_file", "cluster.tls.key_file")
	}

	webTLS, webCert := TLSNone, c.WebCertSource()
	if c.WebServesTLS() {
		webTLS = TLSImplicit
	}
	webPort := c.Web.ListenPort(dev)
	webKeys := with("web.port", "web.plain_http", "web.tls.cert_file", "web.tls.key_file", "web.behind_tls_proxy", "web.client_ca")
	bind := c.Server.BindAddr

	return []Listener{
		{ID: ListenerSMTPMX, Enabled: smtpOn, Addr: bind, Port: mx, TLS: smtpTLS, CertSource: smtpCert, Keys: smtpKeys("smtp.port")},
		{ID: ListenerSubmission, Enabled: smtpOn, Addr: bind, Port: sub, TLS: smtpTLS, CertSource: smtpCert, Keys: smtpKeys("smtp.submission_port")},
		{ID: ListenerSubmissions, Enabled: smtpOn && c.SubmissionsServed(dev), Addr: bind, Port: subs, TLS: TLSImplicit, CertSource: subsCert, Keys: smtpKeys("smtp.submissions_port")},
		{ID: ListenerIMAP, Enabled: imapOn, Addr: bind, Port: imapPlain, TLS: TLSStartTLS, CertSource: mailCert, Keys: mailKeys("imap", "port")},
		{ID: ListenerIMAPS, Enabled: imapOn, Addr: bind, Port: imapTLS, TLS: TLSImplicit, CertSource: mailCert, Keys: mailKeys("imap", "port_tls")},
		{ID: ListenerPOP3, Enabled: pop3On, Addr: bind, Port: pop3Plain, TLS: TLSStartTLS, CertSource: mailCert, Keys: mailKeys("pop3", "port")},
		{ID: ListenerPOP3S, Enabled: pop3On, Addr: bind, Port: pop3TLS, TLS: TLSImplicit, CertSource: mailCert, Keys: mailKeys("pop3", "port_tls")},
		{ID: ListenerLDAPS, Enabled: ldapOn && ldapsPort != 0, Addr: bind, Port: ldapsPort, TLS: TLSImplicit, CertSource: mailCert, Keys: ldapKeys("port")},
		{ID: ListenerLDAP, Enabled: ldapOn && ldapStartTLSPort != 0, Addr: bind, Port: ldapStartTLSPort, TLS: TLSStartTLS, CertSource: mailCert, Keys: ldapKeys("starttls_port")},
		{ID: ListenerWeb, Enabled: true, Addr: bind, Port: webPort, TLS: webTLS, CertSource: webCert, Keys: webKeys},
		{ID: ListenerCalDAV, Enabled: true, Addr: bind, Port: webPort, TLS: webTLS, CertSource: webCert, OnWeb: true, Keys: webKeys},
		{ID: ListenerCardDAV, Enabled: true, Addr: bind, Port: webPort, TLS: webTLS, CertSource: webCert, OnWeb: true, Keys: webKeys},
	}
}
