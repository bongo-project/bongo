package smtp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"
	"github.com/miekg/dns"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/netx"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Relay delivers outbound messages to external SMTP servers.
type Relay struct {
	cfg    *config.SMTPRelay
	logger *slog.Logger
	mtasts *MTASTSCache  // nil unless MTA-STS is enabled
	dane   *daneResolver // nil unless DANE is enabled

	// heloName is the fully-qualified HELO/EHLO name presented to remote SMTP
	// servers, resolved once at startup (see ResolveHELOName). It is immutable
	// after construction: the Relay is shared across queue-worker goroutines.
	// Empty when no qualified name could be derived, in which case sendToHost
	// falls back to an RFC 5321 address literal -- never to "localhost".
	heloName string

	// Test seams, nil/empty in production. mxLookup replaces the MX lookup,
	// tlsaLookup the DNSSEC TLSA lookup and mxPort the SMTP port dialled on
	// an MX host, so the policy paths can be driven end to end against a
	// local server.
	mxLookup   func(ctx context.Context, domain string) (hosts []string, secure bool, err error)
	tlsaLookup func(ctx context.Context, host string) ([]*dns.TLSA, error)
	mxPort     string

	mxDialer *net.Dialer // for hosts the recipient's domain chose
}

const (
	// maxMXHosts is how many mail servers of one domain an attempt tries.
	maxMXHosts = 5
	// An exchange with one host up to the last RCPT may take hostSetupTime plus
	// hostSetupPerRcpt for every recipient, at most hostSetupMax. go-smtp and
	// probeSTARTTLS only bound the silence between two replies.
	hostSetupTime    = 3 * time.Minute
	hostSetupPerRcpt = 5 * time.Second
	hostSetupMax     = 10 * time.Minute
	// hostTransferTime bounds the message itself and the reply to it.
	hostTransferTime = 15 * time.Minute
)

// setupLimit is the time an exchange with n recipients has until DATA. It is a
// variable so that a test can shorten it.
var setupLimit = func(n int) time.Duration {
	return min(hostSetupTime+time.Duration(n)*hostSetupPerRcpt, hostSetupMax)
}

// NewRelay creates a new Relay. heloName is the fully-qualified HELO/EHLO
// name to present on every outbound connection (see ResolveHELOName); pass
// "" when no qualified name could be derived, and sendToHost will fall back
// to an address literal rather than sending "localhost".
func NewRelay(cfg *config.SMTPRelay, heloName string, logger *slog.Logger) *Relay {
	r := &Relay{cfg: cfg, heloName: heloName, logger: logger, mxDialer: netx.NewMXDialer(cfg != nil && cfg.AllowPrivateNetworks)}
	if cfg != nil && cfg.Username != "" && (!cfg.Enabled || cfg.Host == "") {
		logger.Warn("relay: smtp.relay has a user name but no enabled smarthost; the credentials are not used")
	}
	if cfg != nil && cfg.MTASTSEnabled {
		r.mtasts = NewMTASTSCache(cfg.AllowPrivateNetworks)
	}
	if cfg != nil && cfg.DANEEnabled {
		r.dane = newDANEResolver(cfg.DNSSECResolver)
	}
	return r
}

// deliveryTLSPolicy captures the TLS requirements for one outbound MX
// connection, derived from the recipient domain's MTA-STS policy (and, later,
// DANE). The zero value is plain opportunistic STARTTLS.
type deliveryTLSPolicy struct {
	// requireTLS: STARTTLS must be offered and complete with a certificate valid
	// for the MX host; failure defers delivery (never falls back to plaintext).
	requireTLS bool
	// mxAuthorized reports whether this MX host is permitted by the policy. When
	// false under an enforcing policy the MX must be skipped.
	mxAuthorized bool
	// daneTLSA, when set, holds the DNSSEC-authenticated TLSA records the server
	// certificate must match (DANE). It replaces PKIX host verification.
	daneTLSA []*dns.TLSA
	// daneDomain is the recipient domain, which a DANE-TA certificate may name
	// instead of the MX host.
	daneDomain string
	// smarthost marks the operator's own relay host: only it receives the
	// configured credentials, and only it may have a private address.
	smarthost bool
}

// mtaStsPolicyForMX derives the TLS policy for delivering to mxHost in the given
// recipient domain, honouring the domain's MTA-STS policy when enabled. enforce
// mode requires authenticated TLS to a policy-listed MX; testing and none leave
// the existing (verifying) opportunistic behaviour unchanged so a rollout can
// never block delivery.
func (r *Relay) mtaStsPolicyForMX(ctx context.Context, domain, mxHost string) deliveryTLSPolicy {
	if r.mtasts == nil {
		return deliveryTLSPolicy{mxAuthorized: true}
	}
	policy, err := r.mtasts.PolicyFor(ctx, domain)
	if err != nil {
		// A domain that advertises MTA-STS but whose policy we cannot fetch is
		// not enforced (fail open on transient policy-fetch errors), matching
		// common practice.
		r.logger.Warn("relay: MTA-STS policy unavailable, not enforcing", "domain", domain, "error", err)
		return deliveryTLSPolicy{mxAuthorized: true}
	}
	if policy == nil || policy.Mode != MTASTSModeEnforce {
		return deliveryTLSPolicy{mxAuthorized: true}
	}
	return deliveryTLSPolicy{requireTLS: true, mxAuthorized: policy.MXMatches(mxHost)}
}

// Deliver sends a message to external recipients without DSN parameters.
// Returns permanently failed recipients and any temporary error. When some
// recipient domains took the message and others failed, the error is a
// *PartialError.
func (r *Relay) Deliver(ctx context.Context, from string, recipients []string, rawMsg []byte) (permanentFails []string, err error) {
	permanentFails, _, err = r.deliver(ctx, from, recipients, rawMsg, nil)
	return permanentFails, err
}

// DeliverOutbound sends a queued message to its recipients, passing on the
// message's DSN parameters (RET, ENVID, and per-recipient NOTIFY and ORCPT)
// to each remote that advertises the DSN extension.
//
// relayedNoDSN lists the recipients that were accepted by a remote without
// the DSN extension although they asked for NOTIFY=SUCCESS: nothing will
// report their delivery, so the caller sends an "Action: relayed" report
// (RFC 3464 section 2.3.3). With an error it covers only the recipients in
// PartialError.Delivered, which must not be tried again.
func (r *Relay) DeliverOutbound(ctx context.Context, msg *bongov1.OutboundMessage, rawMsg []byte) (permanentFails, relayedNoDSN []string, err error) {
	return r.deliver(ctx, msg.GetSenderEmail(), msg.GetRecipients(), rawMsg, newEnvelopeDSN(msg))
}

func (r *Relay) deliver(ctx context.Context, from string, recipients []string, rawMsg []byte, env *envelopeDSN) (permanentFails, relayedNoDSN []string, err error) {
	if r.cfg != nil && r.cfg.Enabled && r.cfg.Host != "" {
		return r.deliverViaRelay(ctx, from, recipients, rawMsg, env)
	}
	return r.deliverViaMX(ctx, from, recipients, rawMsg, env)
}

func (r *Relay) deliverViaRelay(ctx context.Context, from string, recipients []string, rawMsg []byte, env *envelopeDSN) ([]string, []string, error) {
	r.logger.Debug("relay: delivering via smart relay", "host", r.cfg.Host, "recipients", len(recipients))
	// The smarthost is an operator-configured trusted relay, not an MX resolved
	// from untrusted DNS, so MTA-STS/DANE policy does not apply.
	return r.sendToHostOpts(ctx, r.cfg.Host, from, recipients, rawMsg, deliveryTLSPolicy{mxAuthorized: true, smarthost: true}, env)
}

func (r *Relay) deliverViaMX(ctx context.Context, from string, recipients []string, rawMsg []byte, env *envelopeDSN) ([]string, []string, error) {
	// Group recipients by domain.
	byDomain := make(map[string][]string)
	for _, rcpt := range recipients {
		parts := strings.SplitN(rcpt, "@", 2)
		if len(parts) != 2 {
			continue
		}
		domain := strings.ToLower(parts[1])
		byDomain[domain] = append(byDomain[domain], rcpt)
	}

	// Every domain gets its attempt: one that fails must not keep the message
	// from the others, nor have it sent to them again.
	var permanent, relayed, delivered []string
	var failures []error
	for _, domain := range slices.Sorted(maps.Keys(byDomain)) {
		rcpts := byDomain[domain]
		perm, rel, err := r.deliverToDomain(ctx, domain, from, rcpts, rawMsg, env)
		permanent = append(permanent, perm...)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		relayed = append(relayed, rel...)
		for _, rcpt := range rcpts {
			if !slices.Contains(perm, rcpt) {
				delivered = append(delivered, rcpt)
			}
		}
	}
	switch {
	case len(failures) == 0:
		return permanent, relayed, nil
	case len(delivered) == 0:
		return permanent, nil, summarise(failures)
	}
	return permanent, relayed, &PartialError{Delivered: delivered, Err: summarise(failures)}
}

// PartialError is the error of an attempt that reached some of the recipient
// domains. The recipients in Delivered have the message.
type PartialError struct {
	Delivered []string
	Err       error
}

func (e *PartialError) Error() string { return e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }

// DeliveredRecipients returns the recipients that must not be tried again.
func (e *PartialError) DeliveredRecipients() []string { return e.Delivered }

// summarise keeps the first error and the number of others: the text is stored
// with the message and shown in reports.
func summarise(errs []error) error {
	if len(errs) == 1 {
		return errs[0]
	}
	return fmt.Errorf("%w (and %d more domains failed)", errs[0], len(errs)-1)
}

func (r *Relay) deliverToDomain(ctx context.Context, domain, from string, rcpts []string, rawMsg []byte, env *envelopeDSN) (permanentFails, relayedNoDSN []string, err error) {
	hosts, mxSecure, err := r.lookupMXHosts(ctx, domain)
	if err != nil {
		r.logger.Warn("relay: MX lookup failed", "domain", domain, "error", err)
		return nil, nil, fmt.Errorf("MX lookup for %s: %w", domain, err)
	}
	if len(hosts) == 1 && hosts[0] == "" {
		// Null MX (RFC 7505): the domain accepts no mail at all.
		r.logger.Info("relay: domain accepts no mail (null MX)", "domain", domain)
		return rcpts, nil, nil
	}

	lastErr := errors.New("no usable mail server")
	for _, host := range hosts[:min(len(hosts), maxMXHosts)] {
		port := "25"
		if r.mxPort != "" {
			port = r.mxPort
		}

		pol, err := r.tlsPolicyForMX(ctx, domain, host, mxSecure)
		if err != nil {
			lastErr = err
			r.logger.Warn("relay: MX not used, its TLS policy is not known", "domain", domain, "host", host, "error", err)
			continue
		}
		if !pol.mxAuthorized {
			lastErr = fmt.Errorf("MX %s not authorized by policy for %s", host, domain)
			r.logger.Warn("relay: MX not authorized by policy, skipping", "domain", domain, "host", host)
			continue
		}

		perm, relayed, err := r.sendToHostOpts(ctx, net.JoinHostPort(host, port), from, rcpts, rawMsg, pol, env)
		permanentFails = append(permanentFails, perm...)
		if err == nil {
			return permanentFails, relayed, nil
		}
		// A recipient one host refused for good is not offered to the next.
		rcpts = slices.DeleteFunc(slices.Clone(rcpts), func(a string) bool { return slices.Contains(perm, a) })
		lastErr = err
		r.logger.Warn("relay: MX attempt failed, trying next", "host", host, "error", err)
		if ctx.Err() != nil {
			break
		}
	}
	return permanentFails, nil, fmt.Errorf("all MX hosts failed for %s: %w", domain, lastErr)
}

// lookupMXHosts resolves a recipient domain's MX hosts (preference order) and
// reports whether the MX RRset is DNSSEC-secure (only meaningful when DANE is
// enabled). Falls back to the domain itself (implicit MX / A record) when no MX
// records exist.
func (r *Relay) lookupMXHosts(ctx context.Context, domain string) ([]string, bool, error) {
	if r.mxLookup != nil {
		return r.mxLookup(ctx, domain)
	}
	if r.dane != nil {
		hosts, secure, err := r.dane.secureMX(ctx, domain)
		if err != nil || secure {
			return hosts, secure, err
		}
		// Unsigned: nothing vouches for that answer, so the resolver of this
		// machine is asked as it is without DANE.
	}
	mxRecords, err := net.DefaultResolver.LookupMX(ctx, domain)
	hosts, err := mxHosts(domain, mxRecords, err)
	return hosts, false, err
}

// mxHosts turns the answer to an MX query into the hosts to try, in preference
// order. A domain without MX records is its own mail server (RFC 5321 section
// 5.1). Go reports "no such record" as an error, the same one as for a name
// that does not exist, which then fails when its address is looked up. Any
// other error means that the records are not known, so nothing may be assumed.
func mxHosts(domain string, mxRecords []*net.MX, err error) ([]string, error) {
	var dnsErr *net.DNSError
	if err != nil && (!errors.As(err, &dnsErr) || !dnsErr.IsNotFound) {
		return nil, err
	}
	if len(mxRecords) == 0 {
		return []string{domain}, nil
	}
	sort.Slice(mxRecords, func(i, j int) bool { return mxRecords[i].Pref < mxRecords[j].Pref })
	hosts := make([]string, 0, len(mxRecords))
	for _, mx := range mxRecords {
		hosts = append(hosts, strings.TrimSuffix(mx.Host, "."))
	}
	return hosts, nil
}

// tlsPolicyForMX derives the outbound TLS policy for an MX host, giving DANE
// precedence over MTA-STS (RFC 7672 / RFC 8461 §2). With an error the host must
// not be used: whether DANE applies to it is not known.
func (r *Relay) tlsPolicyForMX(ctx context.Context, domain, host string, mxSecure bool) (deliveryTLSPolicy, error) {
	if mxSecure {
		tlsa, err := r.tlsaRecords(ctx, host)
		if err != nil {
			return deliveryTLSPolicy{}, fmt.Errorf("TLSA lookup for %s: %w", host, err)
		}
		if len(tlsa) > 0 {
			r.logger.Debug("relay: DANE TLSA present, pinning MX certificate", "domain", domain, "host", host, "records", len(tlsa))
			return deliveryTLSPolicy{requireTLS: true, mxAuthorized: true, daneTLSA: tlsa, daneDomain: domain}, nil
		}
	}
	return r.mtaStsPolicyForMX(ctx, domain, host), nil
}

// tlsaRecords returns the DNSSEC-secure TLSA records for an MX host; nil when
// DANE is not enabled.
func (r *Relay) tlsaRecords(ctx context.Context, host string) ([]*dns.TLSA, error) {
	if r.tlsaLookup != nil {
		return r.tlsaLookup(ctx, host)
	}
	if r.dane == nil {
		return nil, nil
	}
	return r.dane.tlsaFor(ctx, host)
}

func (r *Relay) sendToHost(ctx context.Context, addr, from string, recipients []string, rawMsg []byte, pol deliveryTLSPolicy) (permanentFails []string, err error) {
	permanentFails, _, err = r.sendToHostOpts(ctx, addr, from, recipients, rawMsg, pol, nil)
	return permanentFails, err
}

// sendToHostOpts delivers one message to one host. env carries the DSN
// parameters to pass on, or nil for none. All per-connection state (the
// client, what the remote advertises) is local: the Relay is shared across
// queue-worker goroutines.
func (r *Relay) sendToHostOpts(ctx context.Context, addr, from string, recipients []string, rawMsg []byte, pol deliveryTLSPolicy, env *envelopeDSN) (permanentFails, relayedNoDSN []string, err error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}

	setup, cancelSetup := context.WithTimeout(ctx, setupLimit(len(recipients)))
	defer cancelSetup()
	dialer := r.mxDialer
	if pol.smarthost {
		dialer = &net.Dialer{Timeout: 30 * time.Second}
	} else if host == "" {
		return nil, nil, fmt.Errorf("connecting to %s: %w", addr, netx.ErrNoMXHost)
	}
	conn, err := dialer.DialContext(setup, "tcp", addr)
	if errors.Is(err, netx.ErrForbiddenAddress) {
		r.logger.Warn("relay: mail server has a private address, not connecting (smtp.relay.allow_private_networks permits it)", "host", host)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to %s: %w", addr, err)
	}
	// Closing the connection is what ends a read or write in progress, both when
	// the setup takes too long and when ctx ends.
	stopSetup := context.AfterFunc(setup, func() { _ = conn.Close() })
	defer stopSetup()
	defer func() {
		if errors.Is(err, net.ErrClosed) {
			err = fmt.Errorf("%s took too long: %w", addr, err)
		}
	}()

	// wire is the connection the SMTP client ends up speaking over: conn, or
	// the TLS connection wrapped around it once STARTTLS completes.
	wire := conn
	defer func() { _ = wire.Close() }()

	// HELO/EHLO. Must be the first command issued, and never "localhost":
	// go-smtp sends EHLO localhost implicitly if Hello() has not been called,
	// and errors ("Hello called after other methods") if it is called after
	// any other method. r.heloName is empty only when ResolveHELOName could
	// derive no qualified name; addressLiteral is still never "localhost".
	//
	// go-smtp v0.24 cannot STARTTLS an existing client (no exported StartTLS),
	// and NewClientStartTLS fixes the EHLO name to localhost. The greeting,
	// the first EHLO and the STARTTLS exchange therefore run in
	// probeSTARTTLS/startTLSOn, and the go-smtp client takes over the
	// connection afterwards (see greetedConn).
	helo := r.heloName
	if helo == "" {
		helo = addressLiteral(conn.LocalAddr())
	}
	offered, err := probeSTARTTLS(conn, helo)
	if err != nil {
		return nil, nil, fmt.Errorf("EHLO %s to %s: %w", helo, addr, err)
	}

	// STARTTLS. Opportunistic by default; when the recipient domain's policy
	// (DANE, or MTA-STS enforce) requires TLS, a missing or failed STARTTLS
	// defers delivery instead of falling back to plaintext.
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if len(pol.daneTLSA) > 0 {
		// DANE authenticates the server via TLSA matching, not the WebPKI, so
		// disable PKIX verification and match the presented chain to the records.
		tlsa := pol.daneTLSA
		tlsCfg.InsecureSkipVerify = true // #nosec G402 -- authenticated by DANE TLSA below
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if tlsaMatches(tlsa, cs.PeerCertificates, host, pol.daneDomain) {
				return nil
			}
			return fmt.Errorf("DANE: certificate for %s matches no TLSA record", host)
		}
	}
	tlsCompleted := false
	if offered {
		tconn, err := startTLSOn(conn, tlsCfg)
		if err != nil {
			if pol.requireTLS {
				return nil, nil, fmt.Errorf("relay: policy requires authenticated TLS to %s but STARTTLS failed: %w", host, err)
			}
			if !errors.Is(err, errSTARTTLSRefused) {
				// The handshake failed, so the connection is unusable; the
				// attempt is retried like any other transient failure.
				return nil, nil, fmt.Errorf("STARTTLS with %s: %w", addr, err)
			}
			r.logger.Debug("relay: STARTTLS failed, continuing without", "host", host, "error", err)
		} else {
			wire = tconn
			tlsCompleted = true
		}
	} else if pol.requireTLS {
		return nil, nil, fmt.Errorf("relay: policy requires TLS to %s but it does not offer STARTTLS", host)
	}

	// From here go-smtp drives the connection. Its Hello sends the (second,
	// when TLS was not negotiated) EHLO with the same name, which also reads
	// the extensions the remote offers over the final transport. go-smtp caps
	// the length of a reply line but not the number of continuation lines, so
	// its replies are bounded here like the ones read before it.
	client := gosmtp.NewClient(&greetedConn{Conn: &replyLimitConn{Conn: wire}})
	defer client.Close()
	if err := client.Hello(helo); err != nil {
		return nil, nil, fmt.Errorf("EHLO %s to %s: %w", helo, addr, err)
	}

	// Authenticate if credentials are configured, and only to the smarthost they
	// are for.
	hasCreds := pol.smarthost && r.cfg != nil && r.cfg.Username != ""
	allowInsecure := r.cfg != nil && r.cfg.AllowInsecureAuth
	send, authErr := shouldSendAuth(tlsCompleted, hasCreds, allowInsecure)
	if authErr != nil {
		return nil, nil, fmt.Errorf("relay AUTH guard for %s: %w", addr, authErr)
	}
	if send {
		if ok, _ := client.Extension("AUTH"); !ok {
			return nil, nil, fmt.Errorf("relay AUTH for %s: smtp: server doesn't support AUTH", addr)
		}
		auth := sasl.NewPlainClient("", r.cfg.Username, r.cfg.Password)
		if err := client.Auth(auth); err != nil {
			return nil, nil, fmt.Errorf("relay AUTH for %s: %w", addr, wireReply(err))
		}
	}

	// go-smtp sends SIZE only when the remote advertises it, and RET and ENVID
	// only when it advertises DSN.
	mailOpts := &gosmtp.MailOptions{Size: int64(len(rawMsg))}
	if env != nil {
		mailOpts.Return, mailOpts.EnvelopeID = env.mailParams()
	}
	// SMTPUTF8 (RFC 6531). go-smtp sends it only when UTF8 is set, unlike
	// net/smtp, which added it whenever the remote advertised it. Set it when
	// this transaction's sender, recipients or headers carry UTF-8 and the
	// remote advertises it (read after Hello, so over the final transport).
	// When the remote does not advertise it, send without it and let the
	// remote decide, which is what net/smtp did: setting UTF8 then makes
	// go-smtp fail client-side with a non-permanent error and the queue would
	// retry until expiry. Body-only 8-bit text is covered by the BODY=8BITMIME
	// go-smtp adds on its own.
	if ok, _ := client.Extension("SMTPUTF8"); ok && needsSMTPUTF8(from, recipients, rawMsg) {
		mailOpts.UTF8 = true
	}
	if err := client.Mail(from, mailOpts); err != nil {
		return nil, nil, fmt.Errorf("MAIL FROM: %w", wireReply(err))
	}

	var accepted []string
	for _, rcpt := range recipients {
		var rcptOpts *gosmtp.RcptOptions
		if env != nil {
			rcptOpts = env.rcptOptions(rcpt)
		}
		if err := client.Rcpt(rcpt, rcptOpts); err != nil {
			if isPermanentError(err) {
				permanentFails = append(permanentFails, rcpt)
				r.logger.Warn("relay: permanent recipient failure", "rcpt", rcpt, "error", err)
				continue
			}
			return permanentFails, nil, fmt.Errorf("RCPT TO %s: %w", rcpt, wireReply(err))
		}
		accepted = append(accepted, rcpt)
	}

	// If all recipients failed permanently, no need to send DATA.
	if len(permanentFails) == len(recipients) {
		r.quit(client, addr)
		return permanentFails, nil, nil
	}

	// The setup is over: from here the transfer has its own limit.
	if !stopSetup() {
		return permanentFails, nil, fmt.Errorf("delivering to %s: %w", addr, context.Cause(setup))
	}
	transfer, cancelTransfer := context.WithTimeout(ctx, hostTransferTime)
	defer cancelTransfer()
	defer context.AfterFunc(transfer, func() { _ = conn.Close() })()

	wc, err := client.Data()
	if err != nil {
		return permanentFails, nil, fmt.Errorf("DATA: %w", wireReply(err))
	}

	if _, err := wc.Write(rawMsg); err != nil {
		return permanentFails, nil, fmt.Errorf("writing message: %w", errors.Join(err, wc.Close()))
	}

	if err := wc.Close(); err != nil {
		return permanentFails, nil, fmt.Errorf("closing data: %w", wireReply(err))
	}

	// Decide which recipients nothing will report on: the remote accepted
	// them but, without the DSN extension, cannot return a success notice.
	if hasDSN, _ := client.Extension("DSN"); !hasDSN && env != nil {
		relayedNoDSN = env.wantsSuccess(accepted)
	}

	r.quit(client, addr)
	r.logger.Debug("relay: delivered", "host", addr, "from", from, "recipients", len(recipients)-len(permanentFails))
	return permanentFails, relayedNoDSN, nil
}

// quit ends the session. The remote has already answered for every recipient, so
// a failure here changes nothing: treating it as one would send the message again.
func (r *Relay) quit(client *gosmtp.Client, addr string) {
	if err := client.Quit(); err != nil {
		r.logger.Debug("relay: QUIT failed after the message was handled", "host", addr, "error", err)
	}
}

// needsSMTPUTF8 reports whether a transaction carries UTF-8 in the envelope
// sender, any recipient of this call, or the header section of raw (up to the
// first blank line, or all of it when there is none). The body is not
// scanned: 8-bit body text is covered by BODY=8BITMIME.
func needsSMTPUTF8(from string, rcpts []string, raw []byte) bool {
	if hasNonASCII([]byte(from)) {
		return true
	}
	for _, rc := range rcpts {
		if hasNonASCII([]byte(rc)) {
			return true
		}
	}
	end := len(raw)
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		end = i
	}
	if i := bytes.Index(raw[:end], []byte("\n\n")); i >= 0 {
		end = i
	}
	return hasNonASCII(raw[:end])
}

func hasNonASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return true
		}
	}
	return false
}

// isPermanentError checks if an SMTP error is a 5xx permanent failure. A
// go-smtp *SMTPError carries the reply code; its Error() text starts with
// "SMTP error", not the code, so the code is read from the type. Client-side
// validation errors are not SMTPError and are not permanent.
func isPermanentError(err error) bool {
	var se *gosmtp.SMTPError
	if errors.As(err, &se) {
		return se.Code >= 500 && se.Code < 600
	}
	errStr := err.Error()
	return len(errStr) >= 3 && errStr[0] == '5'
}

// shouldSendAuth decides whether AUTH credentials should be transmitted.
// Returns (true, nil) when a relay username/password is configured and either
// STARTTLS completed for this connection or the operator opted in to plaintext
// credentials (smtp.relay.allow_insecure_auth = true); (false, nil) when no
// credentials are configured; and (false, err) when credentials are configured
// but the connection is unencrypted without that opt-in.
func shouldSendAuth(tlsCompleted, hasCreds, allowInsecure bool) (bool, error) {
	if !hasCreds {
		return false, nil
	}
	if tlsCompleted || allowInsecure {
		return true, nil
	}
	return false, fmt.Errorf("relay: refusing to send AUTH over an unencrypted connection to smart host (set smtp.relay.allow_insecure_auth = true to override)")
}
