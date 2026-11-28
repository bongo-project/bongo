//go:build integration

package integration

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const integrationDisclaimer = "INTEGRATION-DISCLAIMER-TEXT"

// writeDKIMKey writes a fresh Ed25519 signing key and returns its file and the
// TXT record that verifies it, so no DNS lookup happens.
func writeDKIMKey(t *testing.T) (file, txt string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	file = filepath.Join(t.TempDir(), "dkim.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return file, "v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)
}

// verifyDKIM checks the captured bytes with a stub resolver for the selector.
func verifyDKIM(t *testing.T, data []byte, txt string) {
	t.Helper()
	vs, err := dkim.VerifyWithOptions(bytes.NewReader(data), &dkim.VerifyOptions{
		LookupTXT: func(domain string) ([]string, error) {
			if domain == "mail._domainkey.localhost" {
				return []string{txt}, nil
			}
			return nil, fmt.Errorf("no record for %s", domain)
		},
	})
	if err != nil || len(vs) == 0 {
		t.Fatalf("DKIM verify: %v (%d signatures)\n%s", err, len(vs), data)
	}
	for _, v := range vs {
		if v.Err != nil {
			t.Fatalf("DKIM signature for %s does not verify: %v\n%s", v.Domain, v.Err, data)
		}
	}
}

// The disclaimer is added before the queue worker signs and before attachments
// are split, so the DKIM signature verifies on the copy the external server
// receives, and a local copy reconstructs to the bytes that were stored.
func TestDisclaimerDKIMAndStorage(t *testing.T) {
	mockAddr, received := mockExternalSMTP(t)
	keyFile, txt := writeDKIMKey(t)

	cfg := config.Defaults()
	cfg.Server.Role = "dev"
	cfg.Server.BindAddr = "127.0.0.1"
	sharedAssignFreePorts(t, cfg)
	cfg.SMTP.Enabled = true
	cfg.SMTP.Relay.Enabled = true
	cfg.SMTP.Relay.Host = mockAddr
	cfg.SMTP.DKIM = config.SMTPDKIMConfig{Domain: "localhost", Selector: "mail", PrivateKeyFile: keyFile}

	a, cancel, _ := sharedStartAgent(t, cfg)
	defer cancel()

	if err := a.Disclaimers.Put("localhost", &bongov1.DomainDisclaimer{Enabled: true, Text: integrationDisclaimer}, "test"); err != nil {
		t.Fatalf("Put disclaimer: %v", err)
	}
	_, err := auth.CreateUser(a, a.Metadata, "carol@localhost", "Carol", "carolpass", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	aliceID, err := auth.CreateUser(a, a.Metadata, "alice@localhost", "Alice", "alicepass", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	resolver := store.NewRecipientResolver(a.AddressStore, a.Store, a.Metadata.System)
	for _, addr := range []string{"alice@localhost", "carol@localhost"} {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, rerr := resolver.ResolveRecipient(addr); rerr == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not resolve", addr)
			}
		}
	}

	wantCaptured := func(t *testing.T, what string) []byte {
		t.Helper()
		select {
		case data := <-received:
			if !bytes.Contains(data, []byte(integrationDisclaimer)) {
				t.Fatalf("%s: relayed message lacks the disclaimer:\n%s", what, data)
			}
			verifyDKIM(t, data, txt)
			return data
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: message not relayed", what)
			return nil
		}
	}

	t.Run("web compose", func(t *testing.T) {
		baseURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Web.Port)
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}
		resp, err := client.PostForm(baseURL+"/login", url.Values{"email": {"admin@localhost"}, "password": {"admin"}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		resp, err = client.PostForm(baseURL+"/compose/send", url.Values{
			"send_id": {composeSendID()}, "to": {"bob@external.example"},
			"subject": {"disclaimer via compose"}, "body": {"Body of the composed message."},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("compose status = %d", resp.StatusCode)
		}
		wantCaptured(t, "compose")
	})

	insecure := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} // #nosec G402 -- self-signed dev certificate
	submit := func(t *testing.T, to, msg string) {
		t.Helper()
		c, err := gosmtp.DialTLS(a.SMTP.SubmissionsAddr(), insecure)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer c.Close()
		if err := c.Hello("client.example"); err != nil {
			t.Fatal(err)
		}
		if err := c.Auth(sasl.NewPlainClient("", "carol@localhost", "carolpass")); err != nil {
			t.Fatalf("AUTH: %v", err)
		}
		if err := c.SendMail("carol@localhost", []string{to}, strings.NewReader(msg)); err != nil {
			t.Fatalf("SendMail: %v", err)
		}
	}

	t.Run("smtp submission", func(t *testing.T) {
		submit(t, "bob@external.example", "From: carol@localhost\r\nTo: bob@external.example\r\nSubject: disclaimer via submission\r\n"+
			"Message-ID: <sub1@client.example>\r\nDate: Mon, 01 Jan 2024 12:00:00 +0000\r\n\r\nBody of the submitted message.\r\n")
		wantCaptured(t, "submission")
	})

	t.Run("local copy with the option off keeps stored bytes", func(t *testing.T) {
		if err := a.Disclaimers.Put("localhost", &bongov1.DomainDisclaimer{Enabled: true, Text: integrationDisclaimer, AllRecipients: true}, "test"); err != nil {
			t.Fatal(err)
		}
		att := bytes.Repeat([]byte("0123456789abcdef"), 6000) // above the split threshold
		attB64 := base64.StdEncoding.EncodeToString(att)
		var wrapped strings.Builder
		for len(attB64) > 76 {
			wrapped.WriteString(attB64[:76] + "\r\n")
			attB64 = attB64[76:]
		}
		wrapped.WriteString(attB64 + "\r\n")
		msg := "From: carol@localhost\r\nTo: alice@localhost\r\nSubject: local disclaimer\r\nMessage-ID: <local1@client.example>\r\n" +
			"Date: Mon, 01 Jan 2024 12:00:00 +0000\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"BND\"\r\n\r\n" +
			"--BND\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nLocal body.\r\n" +
			"--BND\r\nContent-Type: application/octet-stream; name=\"data.bin\"\r\nContent-Disposition: attachment; filename=\"data.bin\"\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			wrapped.String() + "--BND--\r\n"
		submit(t, "alice@localhost", msg)

		var raws []string
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if raws = rawBySubject(t, a.Store, a.Blobs, aliceID, "local disclaimer"); len(raws) > 0 {
				break
			}
		}
		if len(raws) != 1 {
			t.Fatalf("stored copies = %d, want 1", len(raws))
		}
		got := raws[0]
		if !strings.Contains(got, integrationDisclaimer) || !strings.Contains(got, "X-Bongo-Disclaimer: localhost") {
			t.Fatalf("stored local copy lacks the disclaimer:\n%.600s", got)
		}
		if !strings.Contains(got, wrapped.String()) {
			t.Error("attachment bytes changed on the way through")
		}
	})
}
