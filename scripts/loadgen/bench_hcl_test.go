package main

import (
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/config"
)

func TestBenchHCLUsesOnlyKnownKeys(t *testing.T) {
	p, err := pickPorts()
	if err != nil {
		t.Fatal(err)
	}
	src := benchHCL("/data", "/c.pem", "/k.pem", p)
	keys, err := hclKeys(src)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) < 30 {
		t.Fatalf("only %d keys found: the scanner lost track of the file", len(keys))
	}
	for _, k := range keys {
		if !benchKnownKeys[k] {
			t.Errorf("key %q is not in benchKnownKeys: check it against v0.17.0, which refuses an unknown key, then add it", k)
		}
	}
	// A key that is allowed but never written is a stale allowlist.
	have := map[string]bool{}
	for _, k := range keys {
		have[k] = true
	}
	for k := range benchKnownKeys {
		if !have[k] {
			t.Errorf("benchKnownKeys lists %q, which the file does not write", k)
		}
	}
	for _, banned := range []string{"max_open_search_indexes", "ldap_directory", "session_secret", "password"} {
		if strings.Contains(src, banned) {
			t.Errorf("the file mentions %q", banned)
		}
	}
}

func TestBenchHCLLoadsAndValidates(t *testing.T) {
	dir := t.TempDir()
	cert, key, err := writeBenchCert(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pickPorts()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bongo.hcl")
	if err := os.WriteFile(path, []byte(benchHCL(filepath.Join(dir, "data"), cert, key, p)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BONGO_WEB_SESSION_SECRET", "0123456789abcdef0123456789abcdef0123456789a=")
	cfg, _, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
		t.Errorf("certificate pair: %v", err)
	}
	st, err := os.Stat(key)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("key mode %v, %v", st.Mode(), err)
	}
}

func TestPickPortsAreDistinctAndFree(t *testing.T) {
	p, err := pickPorts()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for _, port := range p.all() {
		if port <= 0 || seen[port] {
			t.Fatalf("ports %v", p.all())
		}
		seen[port] = true
	}
	if err := checkPortsFree(p); err != nil {
		t.Errorf("fresh ports reported busy: %v", err)
	}
}

func TestCheckPortsFreeNamesTheBusyPort(t *testing.T) {
	p, err := pickPorts()
	if err != nil {
		t.Fatal(err)
	}
	l, err := listenOn(p.Raft)
	if err != nil {
		t.Skipf("could not take the port back: %v", err)
	}
	defer l.Close()
	err = checkPortsFree(p)
	if err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("got %v", err)
	}
}

func TestRefuseInsideRepo(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(root, "sub", "scratch")
	if err := refuseInsideRepo(inside); err == nil || !strings.Contains(err.Error(), "git repository") {
		t.Errorf("a directory under a .git parent: %v", err)
	}
	// A linked worktree has a .git file rather than a directory.
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := refuseInsideRepo(filepath.Join(wt, "x")); err == nil {
		t.Error("a worktree .git file was not seen")
	}
	if err := refuseInsideRepo(t.TempDir()); err != nil {
		t.Errorf("a plain temporary directory was refused: %v", err)
	}
	// A symlink into a repository is judged by where it leads.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if err := refuseInsideRepo(filepath.Join(link, "scratch")); err == nil {
		t.Error("a symlink into a repository was accepted")
	}
}

func TestHCLKeysRejectsMalformed(t *testing.T) {
	for _, src := range []string{"a {\n", "}\n", "just text\n"} {
		if _, err := hclKeys(src); err == nil {
			t.Errorf("%q was accepted", src)
		}
	}
}

func listenOn(port int) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
}
