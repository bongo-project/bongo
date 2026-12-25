package importer

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
)

const dialTimeout = 30 * time.Second

// connectIMAP connects to an IMAP server the import is about to send a
// password to. With useTLS the connection is TLS from the start. Without it the
// connection is upgraded with STARTTLS, and a server that does not offer it is
// refused: the password goes out in the clear only over loopback, or when
// insecure says the operator accepted that. Certificates are always verified.
// The connection is returned too, for a caller that has to force it closed.
func connectIMAP(host string, port int, useTLS, insecure bool, logger *slog.Logger) (*imapclient.Client, net.Conn, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	dialer := &net.Dialer{Timeout: dialTimeout}

	if useTLS {
		tlsConfig.NextProtos = []string{"imap"}
		conn, err := tls.DialWithDialer(dialer, "tcp", addr, tlsConfig)
		if err != nil {
			return nil, nil, fmt.Errorf("connecting to %s: %w", addr, err)
		}
		return imapclient.New(conn, nil), conn, nil
	}

	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to %s: %w", addr, err)
	}
	return clientOnPlain(conn, tlsConfig, insecure, logger)
}

// clientOnPlain is the part of connectIMAP after an unencrypted connection. The
// address actually reached decides, not the name that was typed.
func clientOnPlain(conn net.Conn, tlsConfig *tls.Config, insecure bool, logger *slog.Logger) (*imapclient.Client, net.Conn, error) {
	remote := conn.RemoteAddr()
	if tcp, ok := remote.(*net.TCPAddr); ok && tcp.IP.IsLoopback() {
		return imapclient.New(conn, nil), conn, nil
	}
	if insecure {
		logger.Warn("sending the password and the mail without encryption", "addr", remote.String())
		return imapclient.New(conn, nil), conn, nil
	}
	client, err := imapclient.NewStartTLS(conn, &imapclient.Options{TLSConfig: tlsConfig})
	if err != nil {
		return nil, nil, fmt.Errorf("no encrypted connection to %s, password not sent: %w", remote, err)
	}
	return client, conn, nil
}
