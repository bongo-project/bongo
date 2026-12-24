package netx

import (
	"errors"
	"net"
	"net/http"
	"time"
)

// The recipient's domain chooses the hosts mail is delivered to, through its MX
// records and its MTA-STS policy host. Both are therefore reached under the
// same address rule as every other host somebody else picks: public addresses
// only, judged after DNS on every connection attempt.

const (
	mxDialTimeout     = 30 * time.Second
	mtaSTSHTTPTimeout = 15 * time.Second
)

// ErrNoMXHost is returned for an empty MX host name, which the dialer of the
// standard library reads as this machine.
var ErrNoMXHost = errors.New("no mail server name")

// NewMXDialer returns the dialer for direct delivery to a recipient's mail
// servers: public addresses unless allowPrivate, on port 25. The port is not
// checked here because the caller sets it.
func NewMXDialer(allowPrivate bool) *net.Dialer {
	return &net.Dialer{
		Timeout:        mxDialTimeout,
		ControlContext: controlFor(func(uint16) bool { return true }, allowPrivate),
	}
}

// NewMTASTSClient returns the HTTP client that fetches MTA-STS policies: port
// 443 on public addresses unless allowPrivate, no proxy, no redirects (RFC 8461
// section 3.3).
func NewMTASTSClient(allowPrivate bool) *http.Client {
	d := &net.Dialer{
		Timeout:        10 * time.Second,
		ControlContext: controlFor(func(p uint16) bool { return p == 443 }, allowPrivate),
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                  nil, // see the file comment of safeclient.go
			DialContext:            d.DialContext,
			ForceAttemptHTTP2:      true,
			TLSHandshakeTimeout:    10 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			DisableKeepAlives:      true,
		},
		Timeout: mtaSTSHTTPTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
