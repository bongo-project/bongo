package smtp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/netx"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func quietRelay(cfg *config.SMTPRelay) *Relay {
	return NewRelay(cfg, "mail.example.test", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// countingListener accepts connections, counts them and hands them to serve.
func countingListener(t *testing.T, serve func(net.Conn)) (net.Listener, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			go serve(c)
		}
	}()
	return l, &n
}

// script is a remote that answers by command word and never says more.
func script(answers map[string]string, seen func(line string)) func(net.Conn) {
	return func(c net.Conn) {
		defer func() { _ = c.Close() }()
		r := bufio.NewReader(c)
		_, _ = fmt.Fprint(c, "220 hi\r\n")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if inData {
				if line == "." {
					inData = false
					_, _ = fmt.Fprint(c, "250 taken\r\n")
				}
				continue
			}
			if seen != nil {
				seen(line)
			}
			word := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
			a, ok := answers[word]
			if !ok {
				a = "250 ok"
			}
			if a == "close" {
				return
			}
			inData = word == "DATA"
			if inData && !ok {
				a = "354 go"
			}
			_, _ = fmt.Fprint(c, a+"\r\n")
		}
	}
}

// The recipient's domain names the hosts, so an internal address is refused
// before anything is connected. The smarthost is the operator's choice.
func TestMXDeliveryRefusesPrivateAddresses(t *testing.T) {
	l, conns := countingListener(t, script(nil, nil))
	addr := l.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	msg := extMessage()

	for _, host := range []string{"localhost", "127.0.0.1", ""} {
		r := quietRelay(&config.SMTPRelay{})
		r.mxPort = port
		r.mxLookup = func(context.Context, string) ([]string, bool, error) { return []string{"127.0.0.1", host}, false, nil }
		perm, _, err := r.DeliverOutbound(t.Context(), msg, dsnRaw)
		if err == nil || len(perm) != 0 {
			t.Errorf("MX %q: permanent %v, err %v: want the delivery deferred", host, perm, err)
		}
		if host != "" && !errors.Is(err, netx.ErrForbiddenAddress) || host == "" && !errors.Is(err, netx.ErrNoMXHost) {
			t.Errorf("MX %q: err %v", host, err)
		}
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("%d connections to an internal address", n)
	}

	r := quietRelay(&config.SMTPRelay{AllowPrivateNetworks: true})
	r.mxPort = port
	r.mxLookup = func(context.Context, string) ([]string, bool, error) { return []string{"localhost"}, false, nil }
	if _, _, err := r.DeliverOutbound(t.Context(), msg, dsnRaw); err != nil {
		t.Errorf("with allow_private_networks: %v", err)
	}
	if _, _, err := quietRelay(&config.SMTPRelay{Enabled: true, Host: addr}).DeliverOutbound(t.Context(), msg, dsnRaw); err != nil {
		t.Errorf("smarthost: %v", err)
	}
}

// A null MX (RFC 7505) says that the domain takes no mail.
func TestNullMXFailsForGood(t *testing.T) {
	r := quietRelay(&config.SMTPRelay{})
	r.mxLookup = func(context.Context, string) ([]string, bool, error) { return []string{""}, false, nil }
	perm, _, err := r.DeliverOutbound(t.Context(), extMessage(), dsnRaw)
	if err != nil || !slices.Equal(perm, extMessage().Recipients) {
		t.Fatalf("permanent %v, err %v", perm, err)
	}
}

// The credentials are for the smarthost. With the relay switched off, no
// recipient's server gets them.
func TestCredentialsGoToTheSmarthostOnly(t *testing.T) {
	var auths atomic.Int32
	l, _ := countingListener(t, script(map[string]string{"EHLO": "250-hi\r\n250 AUTH PLAIN", "AUTH": "235 ok"}, func(line string) {
		if strings.HasPrefix(line, "AUTH") {
			auths.Add(1)
		}
	}))
	cfg := config.SMTPRelay{Username: "u", Password: "p", AllowInsecureAuth: true, Host: l.Addr().String()}
	off := cfg
	if _, _, err := mxRelay(l, &off).DeliverOutbound(t.Context(), extMessage(), dsnRaw); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if auths.Load() != 0 {
		t.Fatal("AUTH sent to a recipient's mail server")
	}
	cfg.Enabled = true
	if _, _, err := quietRelay(&cfg).DeliverOutbound(t.Context(), extMessage(), dsnRaw); err != nil || auths.Load() != 1 {
		t.Fatalf("smarthost: err %v, %d AUTH commands", err, auths.Load())
	}
}

// One failing domain neither keeps the message from the others nor has it sent
// to them again.
func TestPartialDelivery(t *testing.T) {
	good, goodConns := countingListener(t, script(nil, nil))
	bad, _ := countingListener(t, script(map[string]string{"MAIL": "451 later"}, nil))
	_, goodPort, _ := net.SplitHostPort(good.Addr().String())
	_, badPort, _ := net.SplitHostPort(bad.Addr().String())

	r := quietRelay(&config.SMTPRelay{AllowPrivateNetworks: true})
	r.mxLookup = func(_ context.Context, domain string) ([]string, bool, error) {
		r.mxPort = goodPort
		switch domain {
		case "a-bad.test":
			r.mxPort = badPort
		case "z-gone.test":
			return nil, false, errors.New("no answer")
		}
		return []string{"localhost"}, false, nil
	}
	msg := &bongov1.OutboundMessage{SenderEmail: "a@example.com", Recipients: []string{"x@a-bad.test", "y@good.test", "Z@Good.test", "w@z-gone.test"}}
	_, _, err := r.DeliverOutbound(t.Context(), msg, dsnRaw)
	var partial *PartialError
	if !errors.As(err, &partial) || !slices.Equal(partial.DeliveredRecipients(), []string{"y@good.test", "Z@Good.test"}) {
		t.Fatalf("err %v, partial %+v", err, partial)
	}
	if !strings.Contains(err.Error(), "a-bad.test") || !strings.Contains(err.Error(), "1 more") {
		t.Errorf("error text %q", err)
	}
	if goodConns.Load() != 1 {
		t.Errorf("%d connections to the healthy domain", goodConns.Load())
	}
}

// The remote has the message once it answers the final dot.
func TestLostQuitIsNotAFailure(t *testing.T) {
	l, _ := countingListener(t, script(map[string]string{"QUIT": "close"}, nil))
	if _, _, err := mxRelay(l, &config.SMTPRelay{}).DeliverOutbound(t.Context(), extMessage(), dsnRaw); err != nil {
		t.Fatalf("a delivered message would be sent again: %v", err)
	}
}

func TestSlowHostIsCutOff(t *testing.T) {
	old := setupLimit
	setupLimit = func(int) time.Duration { return 200 * time.Millisecond }
	defer func() { setupLimit = old }()
	silent, conns := countingListener(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
	hosts := make([]string, 3*maxMXHosts)
	for i := range hosts {
		hosts[i] = "localhost"
	}
	r := mxRelay(silent, &config.SMTPRelay{})
	r.mxLookup = func(context.Context, string) ([]string, bool, error) { return hosts, false, nil }
	start := time.Now()
	_, _, err := r.DeliverOutbound(t.Context(), extMessage(), dsnRaw)
	if err == nil || !strings.Contains(err.Error(), "took too long") {
		t.Errorf("err %v", err)
	}
	if n := conns.Load(); n != maxMXHosts {
		t.Errorf("%d hosts tried, want %d", n, maxMXHosts)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}

	// The caller's context ends an exchange that is waiting for a reply.
	setupLimit = old
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, _, err := r.DeliverOutbound(ctx, extMessage(), dsnRaw); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("err %v after %v", err, time.Since(start))
	}
	if n := conns.Load(); n != maxMXHosts+1 {
		t.Errorf("%d more hosts tried after the context ended, want 1", n-maxMXHosts)
	}
}

func TestSetupLimit(t *testing.T) {
	if a, b, c := setupLimit(1), setupLimit(10), setupLimit(100000); a >= b || c != hostSetupMax {
		t.Errorf("limits %v, %v, %v", a, b, c)
	}
}

// Whether DANE applies must be known before a host is used.
func TestTLSAErrorSkipsTheHost(t *testing.T) {
	l, conns := countingListener(t, script(nil, nil))
	r := mxRelay(l, &config.SMTPRelay{})
	r.tlsaLookup = func(context.Context, string) ([]*dns.TLSA, error) { return nil, errors.New("bogus") }
	if _, _, err := r.DeliverOutbound(t.Context(), extMessage(), dsnRaw); err == nil || conns.Load() != 0 {
		t.Errorf("err %v, %d connections", err, conns.Load())
	}
	r.tlsaLookup = func(context.Context, string) ([]*dns.TLSA, error) { return nil, nil }
	if _, _, err := r.DeliverOutbound(t.Context(), extMessage(), dsnRaw); err != nil {
		t.Errorf("without TLSA records: %v", err)
	}
}
