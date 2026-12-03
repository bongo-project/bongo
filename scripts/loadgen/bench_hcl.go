package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// benchPorts are the listeners of the server under test, picked once when the
// store is seeded. A single node keeps its own Raft address in its Raft
// configuration, so every run that starts from the seeded bytes must use the
// same ports.
type benchPorts struct {
	Control, Raft, Gossip, Peer, SMTP, Submission, IMAPPlain, IMAPTLS, Web int
	// POP3 and POP3TLS are used only when the benchmark fetches over POP3.
	POP3, POP3TLS int
}

func (p benchPorts) all() []int {
	return []int{p.Control, p.Raft, p.Gossip, p.Peer, p.SMTP, p.Submission, p.IMAPPlain, p.IMAPTLS, p.Web, p.POP3, p.POP3TLS}
}

// pickPorts asks the operating system for eleven free loopback ports. The
// listeners are held until all are chosen, so no port repeats.
func pickPorts() (benchPorts, error) {
	var ls []net.Listener
	defer func() {
		for _, l := range ls {
			_ = l.Close()
		}
	}()
	var ports []int
	for range 11 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return benchPorts{}, fmt.Errorf("pick a free port: %w", err)
		}
		ls = append(ls, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	return benchPorts{ports[0], ports[1], ports[2], ports[3], ports[4], ports[5], ports[6], ports[7], ports[8], ports[9], ports[10]}, nil
}

// checkPortsFree fails, naming the port, when something already listens on one
// of the ports. The machine may be shared with other work.
func checkPortsFree(p benchPorts) error {
	for _, port := range p.all() {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
		if err != nil {
			return fmt.Errorf("port %d is in use: the benchmark needs the ports it seeded with; remove the scratch directory and start again, or stop what holds the port", port)
		}
		_ = l.Close()
	}
	return nil
}

// benchHCLOptions are the keys the file writes only when asked, because a
// server older than the key refuses it. The zero value writes the v0.17.0
// subset.
type benchHCLOptions struct {
	// CompressBlobs is "true", "false" or "" to leave storage.compress_blobs
	// out (the server's own default).
	CompressBlobs string
	// POP3 turns the POP3 listeners on, for the POP3 fetch figures.
	POP3 bool
}

// benchHCL is the configuration of the server under test: one server-role
// node on loopback with the keys both v0.17.0 and the current build accept
// (v0.17.0 refuses an unknown key), and nothing else changed from the
// defaults. The session secret is not here: it goes in the environment.
func benchHCL(dataDir, certFile, keyFile string, p benchPorts, opts ...benchHCLOptions) string {
	var o benchHCLOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	w("server {\n  role = \"server\"\n  name = \"bench-1\"\n  bind_addr = \"127.0.0.1\"\n  advertise_addr = \"127.0.0.1\"\n  control_addr = \"127.0.0.1:%d\"\n}\n", p.Control)
	w("cluster {\n  raft {\n    port = %d\n  }\n  gossip {\n    port = %d\n  }\n  peer_port = %d\n  tls {\n    cert_file = %q\n    key_file = %q\n  }\n}\n",
		p.Raft, p.Gossip, p.Peer, certFile, keyFile)
	w("storage {\n  data_dir = %q\n  pebble {\n  }\n", dataDir)
	if o.CompressBlobs != "" {
		w("  compress_blobs = %s\n", o.CompressBlobs)
	}
	w("}\n")
	w("smtp {\n  enabled = true\n  hostname = \"mail.bongo.test\"\n  port = %d\n  submission_port = %d\n  submissions_port = 0\n", p.SMTP, p.Submission)
	w("  relay {\n    enabled = false\n  }\n  dkim {\n  }\n  tls {\n    cert_file = %q\n    key_file = %q\n  }\n", certFile, keyFile)
	w("  limits {\n    messages_per_minute = 0\n    max_connections = 2000\n    max_connections_per_ip = 2000\n  }\n}\n")
	w("imap {\n  enabled = true\n  port = %d\n  port_tls = %d\n  max_connections = 2000\n  max_connections_per_ip = 2000\n}\n", p.IMAPPlain, p.IMAPTLS)
	if o.POP3 {
		w("pop3 {\n  enabled = true\n  port = %d\n  port_tls = %d\n}\n", p.POP3, p.POP3TLS)
	} else {
		w("pop3 {\n  enabled = false\n}\n")
	}
	w("web {\n  port = %d\n  tls {\n    cert_file = %q\n    key_file = %q\n  }\n}\n", p.Web, certFile, keyFile)
	w("antispam {\n  builtin {\n  }\n  rspamd {\n  }\n}\n")
	w("antivirus {\n  clamav {\n    enabled = false\n  }\n}\n")
	w("pipeline {\n}\ncaldav {\n}\n")
	w("telemetry {\n  prometheus {\n  }\n  log {\n  }\n  pprof = false\n}\n")
	return b.String()
}

// benchKnownKeys are the configuration keys the generated file may use, each
// known to v0.17.0. A key added here must be checked against that tag first:
// an older server refuses a file with an unknown key.
var benchKnownKeys = map[string]bool{
	"server": true, "cluster": true, "storage": true, "smtp": true, "imap": true, "pop3": true, "web": true,
	"antispam": true, "antivirus": true, "telemetry": true,
	"server.role": true, "server.name": true, "server.bind_addr": true, "server.advertise_addr": true, "server.control_addr": true,
	"cluster.raft": true, "cluster.raft.port": true, "cluster.gossip": true, "cluster.gossip.port": true,
	"cluster.peer_port": true, "cluster.tls": true, "cluster.tls.cert_file": true, "cluster.tls.key_file": true,
	"storage.data_dir": true, "storage.pebble": true,
	"smtp.enabled": true, "smtp.hostname": true, "smtp.port": true, "smtp.submission_port": true, "smtp.submissions_port": true,
	"smtp.relay": true, "smtp.relay.enabled": true, "smtp.dkim": true, "smtp.tls": true, "smtp.tls.cert_file": true, "smtp.tls.key_file": true,
	"smtp.limits": true, "smtp.limits.messages_per_minute": true, "smtp.limits.max_connections": true, "smtp.limits.max_connections_per_ip": true,
	"imap.enabled": true, "imap.port": true, "imap.port_tls": true, "imap.max_connections": true, "imap.max_connections_per_ip": true,
	"pop3.enabled": true,
	"web.port":     true, "web.tls": true, "web.tls.cert_file": true, "web.tls.key_file": true,
	"antispam.builtin": true, "antispam.rspamd": true,
	"antivirus.clamav": true, "antivirus.clamav.enabled": true,
	"pipeline": true, "caldav": true,
	"telemetry.prometheus": true, "telemetry.log": true, "telemetry.pprof": true,
}

// hclKeys lists the dotted path of every block and attribute of a file in the
// shape benchHCL writes: one statement a line, a block opens with "name {" and
// closes with "}".
func hclKeys(src string) ([]string, error) {
	var stack, keys []string
	for i, line := range strings.Split(src, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case line == "}":
			if len(stack) == 0 {
				return nil, fmt.Errorf("line %d: unbalanced }", i+1)
			}
			stack = stack[:len(stack)-1]
		case strings.HasSuffix(line, "{"):
			name := strings.TrimSpace(strings.TrimSuffix(line, "{"))
			stack = append(stack, name)
			keys = append(keys, strings.Join(stack, "."))
		default:
			name, _, ok := strings.Cut(line, "=")
			if !ok {
				return nil, fmt.Errorf("line %d: not a block or an attribute", i+1)
			}
			keys = append(keys, strings.Join(append(append([]string(nil), stack...), strings.TrimSpace(name)), "."))
		}
	}
	if len(stack) != 0 {
		return nil, errors.New("unbalanced {")
	}
	sort.Strings(keys)
	return keys, nil
}

// refuseInsideRepo fails when dir, or a directory above it, holds a .git entry
// (a directory, or the file a linked worktree has). The scratch store holds
// mail and the self-signed key, and must never sit where a commit could take
// it.
func refuseInsideRepo(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("scratch directory: %w", err)
	}
	// Resolve what exists so a symlink into the repo is seen for what it is.
	for p := abs; ; p = filepath.Dir(p) {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			abs = filepath.Join(r, strings.TrimPrefix(abs, p))
			break
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	for p := abs; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
			return fmt.Errorf("--bench-dir %s is inside a git repository (%s): use a scratch directory elsewhere", dir, p)
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// writeBenchCert writes a self-signed ECDSA certificate for bongo.test and
// loopback (valid for a day) and its key, mode 0600. The key stays in the
// scratch directory and is never read back or reported.
func writeBenchCert(dir string) (certFile, keyFile string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return "", "", fmt.Errorf("serial: %w", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "mail.bongo.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"bongo.test", "mail.bongo.test"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return "", "", fmt.Errorf("create certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", fmt.Errorf("marshal key: %w", err)
	}
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return "", "", fmt.Errorf("write certificate: %w", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return "", "", fmt.Errorf("write key: %w", err)
	}
	return certFile, keyFile, nil
}
