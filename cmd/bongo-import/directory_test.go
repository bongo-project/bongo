package main

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanDirectorySkipsLinks(t *testing.T) {
	private, root := t.TempDir(), t.TempDir()
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a.eml", "a.mbox", "a.vcf", "a.ics"} {
		write(filepath.Join(private, name))
		write(filepath.Join(root, "own-"+name))
		if err := os.Symlink(filepath.Join(private, name), filepath.Join(root, name)); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
	}
	write(filepath.Join(private, "cur", "1"))
	if err := os.MkdirAll(filepath.Join(root, "md"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(private, "cur"), filepath.Join(root, "md", "cur")); err != nil {
		t.Fatal(err)
	}
	d, err := scanDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.mboxFiles) != 1 || len(d.emlByFolder["INBOX"]) != 1 || len(d.vcfFiles) != 1 || len(d.icsFiles) != 1 || len(d.maildirs) != 0 {
		t.Errorf("found %+v, want one own file of each kind and no Maildir", d)
	}
	if err := uploadFile(http.DefaultClient, "http://127.0.0.1:1/", "vcf", filepath.Join(root, "a.vcf")); err == nil || !strings.Contains(err.Error(), "regular") {
		t.Errorf("uploading a link: %v, want a refusal", err)
	}
}

func TestWebClientProtectsThePassword(t *testing.T) {
	for _, tt := range []struct {
		url      string
		insecure bool
		wantErr  bool
	}{
		{"https://mail.example.org", false, false},
		{"http://localhost:8080", false, false},
		{"http://127.0.0.1:8080", false, false},
		{"http://mail.example.org", false, true},
		{"http://localhost.example.org", false, true},
		{"http://mail.example.org", true, false},
		{"ftp://localhost", true, true},
	} {
		if _, err := webClient(tt.url, "", tt.insecure); (err != nil) != tt.wantErr {
			t.Errorf("webClient(%q, insecure %v) = %v, want an error: %v", tt.url, tt.insecure, err, tt.wantErr)
		}
	}

	posts := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
	}))
	defer srv.Close()
	srv.Config.ErrorLog = nil
	dirWebCAFile = ""
	if _, err := webLogin(srv.URL, "u", "p"); err == nil || posts != 0 {
		t.Errorf("a certificate nobody vouches for was accepted: %v, %d logins", err, posts)
	}
	dirWebCAFile = filepath.Join(t.TempDir(), "ca.pem")
	defer func() { dirWebCAFile = "" }()
	if err := os.WriteFile(dirWebCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := webLogin(srv.URL, "u", "p"); err != nil || posts != 1 {
		t.Errorf("with the CA file: %v, %d logins", err, posts)
	}
}

// A redirect that keeps the method would send the password again.
func TestWebLoginStaysOnTheServer(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	if _, err := webLogin(srv.URL, "u", "p"); err == nil || leaked {
		t.Errorf("followed a redirect to another server: %v, leaked %v", err, leaked)
	}
}
