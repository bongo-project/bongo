// Package ldapauth checks logins against an LDAP or Active Directory server
// and caches the directory state of accounts for a short time.
//
// Rules every change keeps:
//   - A password is only ever sent over TLS (ldaps://, or ldap:// after a
//     successful StartTLS). There is no plain-text fallback and no option to
//     skip certificate verification.
//   - The user is found with the service account and then authenticated by
//     binding as the DN the search returned. The login is escaped as an RFC
//     4515 filter value and validated first; the DN of the admin group
//     filter is escaped too.
//   - An empty password never reaches the server (RFC 4513 section 5.1.2: it
//     would be an unauthenticated bind that many servers accept).
//   - The service account is never bound with a user-supplied password, so a
//     guessing run cannot lock it out.
//   - Errors and logs carry the directory host and a fixed step code, never
//     the library error text, a DN, a filter or a password.
//
// The package does not import internal/auth; auth consumes it through an
// interface.
//
// Importing it has a process-wide side effect: init sets
// ber.MaxPacketLengthBytes to 4 MiB, so every user of go-asn1-ber in the
// binary refuses a BER packet announcing more than that.
package ldapauth

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"

	"github.com/bongo-project/bongo/internal/config"
)

func init() {
	// The library accepts packets up to 2 GiB by default and allocates the
	// announced length. A directory reply never needs more than a few MiB.
	ber.MaxPacketLengthBytes = 4 << 20
}

var (
	// ErrBadCredentials is a wrong password, an unknown user, a user the
	// filter excludes (disabled) or an ambiguous match. The cases are not
	// told apart.
	ErrBadCredentials = errors.New("ldap: invalid credentials")
	// ErrUnavailable means the directory could not answer.
	ErrUnavailable = errors.New("ldap: directory unavailable")
)

// Entry is what the directory knows about one account.
type Entry struct {
	DN          string
	Mail        string
	DisplayName string
	// Admin is true when an admin group is configured and the account is a
	// direct member. Always false without admin_group.
	Admin bool
}

const (
	// CacheTTL is how long directory state is trusted: a user disabled or
	// removed in the directory loses access within this time.
	CacheTTL = 5 * time.Minute

	maxCacheEntries = 10000
	maxConcurrent   = 16
	maxLoginLen     = 320
)

// Directory talks to one LDAP server.
type Directory struct {
	cfg    config.LDAPConfig
	host   string
	logger *slog.Logger
	tlsCfg *tls.Config
	// Connect and request timeouts.
	connectTimeout time.Duration
	requestTimeout time.Duration

	now func() time.Time
	sem chan struct{}
	// searchSem bounds directory searches (autocomplete, the CardDAV book)
	// apart from logins, so typing in a compose box never takes a login slot.
	searchSem chan struct{}
	gal       galState

	mu       sync.Mutex
	cache    map[string]cached
	inflight map[string]*flight
}

type cached struct {
	entry   Entry
	found   bool
	fetched time.Time
}

type flight struct {
	done  chan struct{}
	entry Entry
	found bool
	err   error
}

// New builds a Directory from a validated block. The CA file, if any, is read
// here so a bad path fails at startup.
func New(cfg config.LDAPConfig, logger *slog.Logger) (*Directory, error) {
	cfg = cfg.WithDefaults()
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("ldap: bad url")
	}
	tlsCfg := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, errors.New("ldap: cannot read ca_file")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("ldap: ca_file holds no certificate")
		}
		tlsCfg.RootCAs = pool
	}
	if logger == nil {
		logger = slog.Default()
	}
	connect, request := cfg.Timeouts()
	return &Directory{
		cfg:            cfg,
		host:           u.Hostname(),
		logger:         logger,
		tlsCfg:         tlsCfg,
		connectTimeout: connect,
		requestTimeout: request,
		now:            time.Now,
		sem:            make(chan struct{}, maxConcurrent),
		searchSem:      make(chan struct{}, maxSearchConcurrent),
		gal:            newGalState(),
		cache:          make(map[string]cached),
		inflight:       make(map[string]*flight),
	}, nil
}

// SetClock replaces the clock the cache uses (tests).
func (d *Directory) SetClock(now func() time.Time) { d.now = now }

// AdminGroupConfigured reports whether the directory decides admin rights.
func (d *Directory) AdminGroupConfigured() bool { return d.cfg.AdminGroup != "" }

// AutoProvision reports auto_provision.
func (d *Directory) AutoProvision() bool { return d.cfg.AutoProvision }

// NormaliseLogin validates a login and returns it lower-cased: a bare
// address of at most 320 bytes without control characters or NUL. The
// filter-escaping that follows is the second line of defence.
func NormaliseLogin(login string) (string, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	if login == "" || len(login) > maxLoginLen {
		return "", ErrBadCredentials
	}
	for _, r := range login {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '<' || r == '>' || r == '"' || r == ',' || r == ';' || r == '(' || r == ')' || r == '\\' {
			return "", ErrBadCredentials
		}
	}
	at := strings.LastIndexByte(login, '@')
	if at <= 0 || at == len(login)-1 || strings.Count(login, "@") != 1 {
		return "", ErrBadCredentials
	}
	return login, nil
}

// session is one connection used for one attempt.
type session struct {
	d    *Directory
	conn *ldap.Conn
	// fail reports an unavailable directory. Logins log every failure; the
	// search path uses a throttled reporter.
	fail func(step string)
}

func (d *Directory) acquire() (release func(), err error) {
	t := time.NewTimer(d.requestTimeout)
	defer t.Stop()
	select {
	case d.sem <- struct{}{}:
		return func() { <-d.sem }, nil
	case <-t.C:
		d.fail("timeout")
		return nil, ErrUnavailable
	}
}

// fail logs an unavailable directory: the host and a fixed step code only.
func (d *Directory) fail(step string) {
	d.logger.Warn("ldap: directory unavailable", "host", d.host, "step", step)
}

func (d *Directory) open() (*session, error) { return d.openWith(d.fail) }

// openWith is open with the reporter for connection failures.
func (d *Directory) openWith(fail func(step string)) (*session, error) {
	u, err := url.Parse(d.cfg.URL)
	if err != nil {
		fail("connect")
		return nil, ErrUnavailable
	}
	port := u.Port()
	if port == "" {
		port = ldap.DefaultLdapPort
		if u.Scheme == "ldaps" {
			port = ldap.DefaultLdapsPort
		}
	}
	// One deadline bounds the whole attempt: dial, TLS, binds and searches.
	// The library's own timeout covers only waiting for a response, and its
	// StartTLS runs the handshake with no deadline at all, so a server that
	// answers StartTLS and then stalls would otherwise hold a slot forever.
	deadline := time.Now().Add(d.requestTimeout)
	dialer := &net.Dialer{Timeout: d.connectTimeout, Deadline: deadline}
	raw, err := dialer.Dial("tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		fail("connect")
		return nil, ErrUnavailable
	}
	if err := raw.SetDeadline(deadline); err != nil {
		_ = raw.Close()
		fail("connect")
		return nil, ErrUnavailable
	}
	nc := raw
	if u.Scheme == "ldaps" {
		tc := tls.Client(raw, d.tlsCfg.Clone())
		if err := tc.Handshake(); err != nil {
			_ = raw.Close()
			fail("tls")
			return nil, ErrUnavailable
		}
		nc = tc
	}
	conn := ldap.NewConn(nc, u.Scheme == "ldaps")
	conn.Start()
	conn.SetTimeout(d.requestTimeout)
	if u.Scheme == "ldap" {
		// No bind, and so no password, before the channel is encrypted.
		if err := conn.StartTLS(d.tlsCfg.Clone()); err != nil {
			_ = conn.Close()
			fail("tls")
			return nil, ErrUnavailable
		}
	}
	return &session{d: d, conn: conn, fail: fail}, nil
}

func (s *session) close() { _ = s.conn.Close() }

// serviceBind binds as the service account. Its password is the configured
// one and nothing a client supplied.
func (s *session) serviceBind() error {
	if err := s.conn.Bind(s.d.cfg.BindDN, s.d.cfg.BindPassword); err != nil {
		s.fail("service_bind")
		return ErrUnavailable
	}
	return nil
}

// find searches for the one entry carrying login. found is false for no
// match; an ambiguous match is also reported as not found (and logged with
// the count only).
func (s *session) find(login string) (e Entry, found bool, err error) {
	d := s.d
	filter := fmt.Sprintf("(&%s(%s=%s))", d.cfg.UserFilter, d.cfg.MailAttribute, ldap.EscapeFilter(login))
	res, err := s.conn.Search(ldap.NewSearchRequest(
		d.cfg.UserBase, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, searchTimeLimit(d.requestTimeout), false, filter,
		[]string{d.cfg.MailAttribute, d.cfg.DisplayNameAttribute}, nil))
	if err != nil {
		if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
			d.logger.Warn("ldap: ambiguous user match refused", "host", d.host, "entries", 2)
			return Entry{}, false, nil
		}
		if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
			// The user base itself does not exist: every login would fail
			// as not found, so say why. The caller still sees not found.
			d.logger.Warn("ldap: user base not found", "host", d.host, "step", "search")
			return Entry{}, false, nil
		}
		d.fail("search")
		return Entry{}, false, ErrUnavailable
	}
	switch len(res.Entries) {
	case 0:
		return Entry{}, false, nil
	case 1:
	default:
		d.logger.Warn("ldap: ambiguous user match refused", "host", d.host, "entries", len(res.Entries))
		return Entry{}, false, nil
	}
	ent := res.Entries[0]
	// The match must really carry the login: a server that ignores or
	// loosely applies the filter must not let another entry through.
	match := false
	for _, v := range ent.GetAttributeValues(d.cfg.MailAttribute) {
		if strings.EqualFold(strings.TrimSpace(v), login) {
			match = true
		}
	}
	if !match {
		return Entry{}, false, nil
	}
	return Entry{
		DN:          ent.DN,
		Mail:        login,
		DisplayName: strings.TrimSpace(ent.GetAttributeValue(d.cfg.DisplayNameAttribute)),
	}, true, nil
}

// isAdmin runs on a connection bound as the service account.
func (s *session) isAdmin(dn string) (bool, error) {
	d := s.d
	if d.cfg.AdminGroup == "" {
		return false, nil
	}
	filter := fmt.Sprintf("(%s=%s)", d.cfg.GroupMemberAttribute, ldap.EscapeFilter(dn))
	res, err := s.conn.Search(ldap.NewSearchRequest(
		d.cfg.AdminGroup, ldap.ScopeBaseObject, ldap.NeverDerefAliases,
		1, searchTimeLimit(d.requestTimeout), false, filter, []string{"dn"}, nil))
	if err != nil {
		if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
			return false, nil
		}
		d.fail("search")
		return false, ErrUnavailable
	}
	return len(res.Entries) > 0, nil
}

// timingDN is a DN that cannot exist. Binding to it with the supplied
// password gives the unknown-user path the same operations as a wrong
// password, without touching any real account.
func (d *Directory) timingDN() string {
	return "cn=bongo-timing-equaliser," + d.cfg.UserBase
}

// Verify checks login and password. It returns ErrBadCredentials for an
// unknown, excluded (disabled) or ambiguous user and for a wrong password, and
// ErrUnavailable when the directory cannot answer. The operation sequence is
// the same for all the bad-credential cases: service bind, search, one bind.
func (d *Directory) Verify(login, password string) (Entry, error) {
	login, err := NormaliseLogin(login)
	if err != nil {
		return Entry{}, ErrBadCredentials
	}
	// Refused here, not left to the library: an empty password would be an
	// unauthenticated bind and succeed on many servers.
	if password == "" {
		return Entry{}, ErrBadCredentials
	}
	release, err := d.acquire()
	if err != nil {
		return Entry{}, err
	}
	defer release()
	s, err := d.open()
	if err != nil {
		return Entry{}, err
	}
	defer s.close()
	if err := s.serviceBind(); err != nil {
		return Entry{}, err
	}
	ent, found, err := s.find(login)
	if err != nil {
		return Entry{}, err
	}
	bindDN := ent.DN
	if !found {
		bindDN = d.timingDN()
	}
	if berr := s.conn.Bind(bindDN, password); berr != nil {
		if found && !ldap.IsErrorWithCode(berr, ldap.LDAPResultInvalidCredentials) {
			if ldap.IsErrorWithCode(berr, ldap.ErrorEmptyPassword) {
				return Entry{}, ErrBadCredentials
			}
			d.fail("user_bind")
			return Entry{}, ErrUnavailable
		}
		return Entry{}, ErrBadCredentials
	}
	if !found {
		// A server that accepts a bind to a DN that does not exist: refuse.
		return Entry{}, ErrBadCredentials
	}
	if d.cfg.AdminGroup != "" {
		if err := s.serviceBind(); err != nil {
			return Entry{}, err
		}
		if ent.Admin, err = s.isAdmin(ent.DN); err != nil {
			return Entry{}, err
		}
	}
	d.put(login, ent, true)
	return ent, nil
}

// Lookup returns the directory state of login, from the cache while it is
// younger than CacheTTL. found is false when the directory has no usable
// entry (removed, or excluded by the user filter). An error means the state
// is unknown and the caller must fail closed. Concurrent lookups of one login
// share one directory round trip.
func (d *Directory) Lookup(login string) (Entry, bool, error) {
	login, err := NormaliseLogin(login)
	if err != nil {
		return Entry{}, false, nil
	}
	d.mu.Lock()
	if c, ok := d.cache[login]; ok && d.now().Sub(c.fetched) < CacheTTL {
		d.mu.Unlock()
		return c.entry, c.found, nil
	}
	if f, ok := d.inflight[login]; ok {
		d.mu.Unlock()
		<-f.done
		return f.entry, f.found, f.err
	}
	f := &flight{done: make(chan struct{})}
	d.inflight[login] = f
	d.mu.Unlock()

	f.entry, f.found, f.err = d.fetch(login)

	d.mu.Lock()
	delete(d.inflight, login)
	d.mu.Unlock()
	if f.err == nil {
		d.put(login, f.entry, f.found)
	}
	close(f.done)
	return f.entry, f.found, f.err
}

func (d *Directory) fetch(login string) (Entry, bool, error) {
	release, err := d.acquire()
	if err != nil {
		return Entry{}, false, err
	}
	defer release()
	s, err := d.open()
	if err != nil {
		return Entry{}, false, err
	}
	defer s.close()
	if err := s.serviceBind(); err != nil {
		return Entry{}, false, err
	}
	ent, found, err := s.find(login)
	if err != nil || !found {
		return Entry{}, false, err
	}
	if ent.Admin, err = s.isAdmin(ent.DN); err != nil {
		return Entry{}, false, err
	}
	return ent, true, nil
}

// put stores directory state. Only logins of accounts that exist locally, or
// that just authenticated, reach it, so an attacker cannot fill the cache.
func (d *Directory) put(login string, e Entry, found bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	if len(d.cache) >= maxCacheEntries {
		for k, c := range d.cache {
			if now.Sub(c.fetched) >= CacheTTL {
				delete(d.cache, k)
			}
		}
		for k := range d.cache {
			if len(d.cache) < maxCacheEntries {
				break
			}
			delete(d.cache, k)
		}
	}
	d.cache[login] = cached{entry: e, found: found, fetched: now}
}
