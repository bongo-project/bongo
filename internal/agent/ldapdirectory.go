package agent

import (
	"fmt"
	"net"
	"strconv"

	"github.com/bongo-project/bongo/internal/ldapauth"
	"github.com/bongo-project/bongo/internal/ldapd"
)

// ldapdDirectory adapts the directory source the CardDAV Directory book uses
// to the LDAP listener, so both views share one source and one hiding rule
// (store.DirectoryHidden, disabled domains, the upstream directory only for
// addresses that are not local records).
type ldapdDirectory struct{ src *directorySource }

func (d ldapdDirectory) DomainOf(userID string) (string, error) { return d.src.DomainOf(userID) }

func (d ldapdDirectory) Entries(domain string) ([]ldapd.Entry, error) {
	entries, err := d.src.Entries(domain)
	if err != nil {
		return nil, err
	}
	out := make([]ldapd.Entry, len(entries))
	for i, e := range entries {
		out[i] = ldapd.Entry{Address: e.Address, DisplayName: e.DisplayName}
	}
	return out, nil
}

// startLDAPDirectory starts the read-only LDAP directory listener. It uses the
// certificate holder IMAP and POP3 share (ACME aware), whether or not those
// two are enabled. A failure fails startup: the operator asked for the
// service.
func (a *Agent) startLDAPDirectory() error {
	cfg := a.Config.LDAPDirectory
	isDev := a.Config.Server.Role == "dev"

	tlsCfg, err := a.mailListenerTLS(
		"imap/pop3",
		a.Config.Cluster.TLS.CertFile,
		a.Config.Cluster.TLS.KeyFile,
		[]string{"localhost", "127.0.0.1"},
	)
	if err != nil {
		return fmt.Errorf("ldap-directory: resolving TLS config: %w", err)
	}

	dir := ldapdDirectory{src: &directorySource{ps: a.Store, ldap: func() *ldapauth.Directory { return a.ldapDir }, logger: a.logger}}
	srv := ldapd.NewServer(a.Auth, dir, tlsCfg, ldapd.Settings{
		SizeLimit:           cfg.SizeLimitOrDefault(),
		MaxConnections:      cfg.MaxConnections,
		MaxConnectionsPerIP: cfg.MaxConnectionsPerIP,
		RequestsPerSecond:   cfg.RequestRateOrDefault(),
		IdleTimeout:         cfg.IdleTimeoutDuration(),
		RequestTimeout:      cfg.RequestTimeoutDuration(),
	}, a.logger)

	ldapsPort, startTLSPort := cfg.ListenPorts(isDev)
	var ldapsAddr, startTLSAddr string
	if ldapsPort != 0 {
		ldapsAddr = net.JoinHostPort(a.Config.Server.BindAddr, strconv.Itoa(ldapsPort))
	}
	if startTLSPort != 0 {
		startTLSAddr = net.JoinHostPort(a.Config.Server.BindAddr, strconv.Itoa(startTLSPort))
	}
	if err := srv.Listen(ldapsAddr, startTLSAddr); err != nil {
		return fmt.Errorf("ldap-directory listen: %w", err)
	}
	a.LDAPDirectory = srv
	go func() {
		if err := srv.Serve(); err != nil {
			a.logger.Error("ldap-directory: server error", "error", err)
		}
	}()
	a.logger.Info("ldap-directory: started", "ldaps", ldapsAddr, "starttls", startTLSAddr)
	return nil
}
