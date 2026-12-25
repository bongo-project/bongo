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
	web := &webSession{client: http.DefaultClient, baseURL: "http://127.0.0.1:1"}
	if _, err := web.uploadFile("/contacts/import", "vcf", filepath.Join(root, "a.vcf")); err == nil || !strings.Contains(err.Error(), "regular") {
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
	web := fakeWeb(nil)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		web(w, r)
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

const fakeCSRF = "token-1"

// fakeWeb answers as the web interface does: the login page again, with 200,
// to a wrong password, and an upload with a redirect that carries the outcome.
func fakeWeb(upload http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		signedIn := false
		if c, err := r.Cookie(webSessionCookie); err == nil {
			signedIn = c.Value == "ok"
		}
		switch {
		case r.URL.Path == "/login" && r.Method == http.MethodPost:
			switch {
			case r.FormValue("password") != "p":
				return
			case r.FormValue("email") == "twofactor":
				http.SetCookie(w, &http.Cookie{Name: webPendingCookie, Value: "x", Path: "/"})
			case r.FormValue("email") != "":
				http.SetCookie(w, &http.Cookie{Name: webSessionCookie, Value: "ok", Path: "/"})
			}
			http.Redirect(w, r, "/login/done", http.StatusSeeOther)
		case r.URL.Path == "/contacts" && signedIn:
			_, _ = w.Write([]byte(`<html><body hx-headers="{&#34;X-CSRF-Token&#34;:&#34;` + fakeCSRF + `&#34;}">`))
		case strings.HasSuffix(r.URL.Path, "/import") && signedIn && r.Header.Get(webCSRFHeader) == fakeCSRF:
			upload(w, r)
		case r.Method == http.MethodPost:
			http.Error(w, "Forbidden", http.StatusForbidden)
		}
	}
}

func TestWebLoginNeedsASession(t *testing.T) {
	srv := httptest.NewServer(fakeWeb(nil))
	defer srv.Close()
	for _, tt := range []struct{ user, pass, wantErr string }{
		{"u", "p", ""},
		{"u", "wrong", "wrong user name or password"},
		{"twofactor", "p", "two-factor"},
	} {
		s, err := webLogin(srv.URL+"/", tt.user, tt.pass)
		if tt.wantErr == "" {
			if err != nil || s.csrf != fakeCSRF {
				t.Errorf("%s: %+v, %v", tt.user, s, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("%s/%s: %v, want an error with %q", tt.user, tt.pass, err, tt.wantErr)
		}
	}
}

func TestUploadFileReportsTheOutcome(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.vcf")
	if err := os.WriteFile(file, []byte("card"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		location string
		status   int
		partial  bool
		wantErr  bool
	}{
		{"/contacts?flash=contacts-imported", http.StatusSeeOther, false, false},
		{"/contacts?flash=contacts-imported-some-skipped", http.StatusSeeOther, true, false},
		{"/calendar?flash=events-imported-some-failed", http.StatusSeeOther, true, false},
		{"/contacts?flash=quota-exceeded", http.StatusSeeOther, false, true},
		{"/contacts?flash=no-file-uploaded", http.StatusSeeOther, false, true},
		{"/login", http.StatusSeeOther, false, true},
		{"", http.StatusOK, false, true},
		{"", http.StatusUnprocessableEntity, false, true},
	} {
		srv := httptest.NewServer(fakeWeb(func(w http.ResponseWriter, r *http.Request) {
			if f, _, err := r.FormFile("vcf"); err != nil {
				t.Errorf("no file: %v", err)
			} else {
				f.Close()
			}
			if tt.location != "" {
				w.Header().Set("Location", tt.location)
			}
			w.WriteHeader(tt.status)
		}))
		s, err := webLogin(srv.URL, "u", "p")
		if err != nil {
			t.Fatal(err)
		}
		partial, err := s.uploadFile("/contacts/import", "vcf", file)
		if (err != nil) != tt.wantErr || partial != tt.partial {
			t.Errorf("%d %q: partial %v, %v; want partial %v, an error: %v", tt.status, tt.location, partial, err, tt.partial, tt.wantErr)
		}
		srv.Close()
	}
}
