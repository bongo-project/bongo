package importer

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/bongo-project/bongo/internal/testutil"
)

// farConn is a loopback connection that claims to reach another computer.
type farConn struct{ net.Conn }

func (farConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 143} }

type wire struct {
	sync.Mutex
	bytes.Buffer
}

func (w *wire) Write(p []byte) (int, error) {
	w.Lock()
	defer w.Unlock()
	return w.Buffer.Write(p)
}

func (w *wire) has(s string) bool {
	w.Lock()
	defer w.Unlock()
	return strings.Contains(w.String(), s)
}

// recordConn keeps what the client puts on the wire.
type recordConn struct {
	net.Conn
	sent *wire
}

func (c recordConn) Write(p []byte) (int, error) {
	_, _ = c.sent.Write(p)
	return c.Conn.Write(p)
}

func startIMAP(t *testing.T, tlsConfig *tls.Config) (string, *imapmemserver.User) {
	t.Helper()
	mem := imapmemserver.New()
	user := imapmemserver.NewUser("bob", "secret-word")
	if err := user.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(user)
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		TLSConfig:    tlsConfig,
		InsecureAuth: true,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), user
}

func TestPasswordNeedsAnEncryptedConnection(t *testing.T) {
	ca := testutil.NewCA(t, "import test")
	trusted := x509.NewCertPool()
	trusted.AppendCertsFromPEM(ca.CertPEM)
	server := &tls.Config{Certificates: []tls.Certificate{ca.Issue(t, "localhost")}}

	for _, tt := range []struct {
		name      string
		server    *tls.Config
		roots     *x509.CertPool
		near      bool
		insecure  bool
		wantErr   bool
		wantClear bool
	}{
		{name: "starttls", server: server, roots: trusted},
		{name: "no starttls offered", wantErr: true},
		{name: "certificate not trusted", server: server, roots: x509.NewCertPool(), wantErr: true},
		{name: "accepted by the operator", insecure: true, wantClear: true},
		{name: "this computer", near: true, wantClear: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr, _ := startIMAP(t, tt.server)
			raw, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			sent := &wire{}
			conn := net.Conn(recordConn{raw, sent})
			if !tt.near {
				conn = farConn{conn}
			} else {
				conn = raw
			}
			c, _, err := clientOnPlain(conn, &tls.Config{RootCAs: tt.roots, ServerName: "localhost"}, tt.insecure, slog.New(slog.DiscardHandler))
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			defer c.Close()
			if err := c.Login("bob", "secret-word").Wait(); err != nil {
				t.Fatal(err)
			}
			if clear := tt.near || sent.has("secret-word"); clear != tt.wantClear {
				t.Errorf("password in the clear = %v, want %v", clear, tt.wantClear)
			}
		})
	}
}

// Tags found on a second copy go to the message with that Message-ID and no
// other, and never as a spam report.
func TestTagMergeChangesOnlyThatMessage(t *testing.T) {
	addr, _ := startIMAP(t, nil)
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	var portNum int
	if _, err := fmt.Sscan(port, &portNum); err != nil {
		t.Fatal(err)
	}
	im := NewImporter(Config{Host: host, Port: portNum, User: "bob", Pass: "secret-word"}, nil, slog.New(slog.DiscardHandler))
	c, err := im.connectDst()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The second id contains the first, which a header search matches too.
	for _, id := range []string{"<a@example.org>", "<x<a@example.org>", "<b@example.org>"} {
		msg := []byte("Message-ID: " + id + "\r\nSubject: x\r\n\r\nbody\r\n")
		cmd := c.Append("INBOX", int64(len(msg)), nil)
		if _, err := cmd.Write(msg); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	merged := im.applyPendingTagMerges(context.Background(), c, map[string]*msgIDEntry{
		"<a@example.org>": {dstFolder: "INBOX", pendingTags: []string{"work", "junk", "notjunk"}},
		"<b@example.org>": {dstFolder: "INBOX", pendingTags: []string{"junk"}},
	})
	if merged != 1 {
		t.Errorf("merged = %d, want 1", merged)
	}
	msgs, err := c.Fetch(imap.SeqSetNum(1, 2, 3), &imap.FetchOptions{Flags: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		got = append(got, strings.ToLower(fmt.Sprint(m.Flags)))
	}
	if want := []string{"[$work]", "[]", "[]"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("flags = %v, want %v", got, want)
	}
}
