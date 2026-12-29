package mail

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
)

func TestDKIMSignerNil(t *testing.T) {
	var signer *DKIMSigner
	msg := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: test\r\n\r\nHello")

	result, err := signer.Sign(msg)
	if err != nil {
		t.Fatalf("Sign with nil signer: %v", err)
	}
	if string(result) != string(msg) {
		t.Error("nil signer should return message unchanged")
	}
}

func TestDKIMSignerEd25519(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}

	signer := NewDKIMSignerFromKey("test", "example.com", priv)

	msg := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: test\r\nDate: Thu, 01 Jan 2024 00:00:00 +0000\r\nMessage-ID: <test@example.com>\r\nContent-Type: text/plain\r\n\r\nHello")

	signed, err := signer.Sign(msg)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	if !strings.Contains(string(signed), "DKIM-Signature") {
		t.Error("signed message should contain DKIM-Signature header")
	}

	// Verify it still contains the original content.
	if !strings.Contains(string(signed), "Hello") {
		t.Error("signed message should contain original body")
	}
}

func TestDKIMHeaderKeys(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want string
	}{
		{
			name: "one of each of the usual fields",
			msg: "From: alice@example.com\r\nTo: bob@example.org\r\nSubject: test\r\n" +
				"Date: Thu, 01 Jan 2026 00:00:00 +0000\r\nMessage-ID: <1@example.com>\r\n" +
				"Content-Type: text/plain\r\n\r\nHello",
			want: "from:from:reply-to:to:to:cc:subject:subject:date:date:" +
				"message-id:message-id:content-type:content-type:content-transfer-encoding",
		},
		{
			name: "every covered field present",
			msg: "From: alice@example.com\r\nSender: carol@example.com\r\nReply-To: alice@example.com\r\n" +
				"To: bob@example.org\r\nCc: dave@example.org\r\nSubject: test\r\n" +
				"Date: Thu, 01 Jan 2026 00:00:00 +0000\r\nMessage-ID: <1@example.com>\r\n" +
				"Content-Type: text/plain\r\nContent-Transfer-Encoding: 7bit\r\n\r\nHello",
			want: "from:from:reply-to:reply-to:to:to:cc:cc:subject:subject:date:date:" +
				"message-id:message-id:content-type:content-type:" +
				"content-transfer-encoding:content-transfer-encoding",
		},
		{
			name: "no covered field but From",
			msg:  "From: alice@example.com\r\nX-Other: 1\r\n\r\nHello",
			want: "from:from:reply-to:to:cc:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "names match without case and with space before the colon",
			msg:  "FROM: alice@example.com\r\nsubject : test\r\nREPLY-TO\t: alice@example.com\r\n\r\nHello",
			want: "from:from:reply-to:reply-to:to:cc:subject:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "a repeated field is listed once per instance and once more",
			msg:  "From: alice@example.com\r\nTo: bob@example.org\r\nTo: dave@example.org\r\n\r\nHello",
			want: "from:from:reply-to:to:to:to:cc:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "instances over the bound are not listed",
			msg:  "From: alice@example.com\r\n" + strings.Repeat("Cc: dave@example.org\r\n", 50) + "\r\nHello",
			want: "from:from:reply-to:to:cc:cc:cc:cc:cc:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "a folded line is not a field",
			msg:  "From: alice@example.com\r\nSubject: one\r\n Cc: two\r\n\tTo: three\r\n\r\nHello",
			want: "from:from:reply-to:to:cc:subject:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "the body is not read",
			msg:  "From: alice@example.com\r\n\r\nCc: dave@example.org\r\nSender: carol@example.com\r\n",
			want: "from:from:reply-to:to:cc:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "bare LF line endings",
			msg:  "From: alice@example.com\nCc: dave@example.org\n\nReply-To: carol@example.com\n",
			want: "from:from:reply-to:to:cc:cc:subject:date:message-id:content-type:content-transfer-encoding",
		},
		{
			name: "a longer name is another field",
			msg:  "From: alice@example.com\r\nX-To: bob@example.org\r\nTo-Do: nothing\r\n\r\nHello",
			want: "from:from:reply-to:to:cc:subject:date:message-id:content-type:content-transfer-encoding",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(dkimHeaderKeys([]byte(tt.msg)), ":"); got != tt.want {
				t.Errorf("dkimHeaderKeys:\n got %s\nwant %s", got, tt.want)
			}
		})
	}
}

// dkimVerifies reports whether the one DKIM signature of msg verifies against
// pub. The key record is answered here; no DNS lookup is made.
func dkimVerifies(t *testing.T, msg []byte, pub ed25519.PublicKey) bool {
	t.Helper()
	record := "v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)
	lookupTXT := func(name string) ([]string, error) {
		if name != "test._domainkey.example.com" {
			t.Errorf("unexpected key lookup for %q", name)
			return nil, errors.New("no such key")
		}
		return []string{record}, nil
	}
	verifications, err := dkim.VerifyWithOptions(bytes.NewReader(msg), &dkim.VerifyOptions{LookupTXT: lookupTXT})
	if err != nil {
		t.Fatalf("dkim.VerifyWithOptions: %v", err)
	}
	if len(verifications) != 1 {
		t.Fatalf("got %d signatures, want 1", len(verifications))
	}
	return verifications[0].Err == nil
}

// TestDKIMSignatureFailsOnAddedHeader signs a message and then puts a header
// field above the signature, as someone replaying a kept copy would. A field
// the signature covers must break it, whether the message held none of that
// name or one already; a field it does not cover must not.
func TestDKIMSignatureFailsOnAddedHeader(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	signer := NewDKIMSignerFromKey("test", "example.com", priv)

	msg := []byte("From: Alice <alice@example.com>\r\nTo: bob@example.org\r\nSubject: Invoice\r\n" +
		"Date: Thu, 01 Jan 2026 00:00:00 +0000\r\nMessage-ID: <1@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nHello\r\n")
	signed, err := signer.Sign(msg)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !dkimVerifies(t, signed, pub) {
		t.Fatal("the signed message does not verify as sent")
	}

	tests := []struct {
		name  string
		added string
		valid bool
	}{
		{"Reply-To where there was none", "Reply-To: mallory@attacker.example", false},
		{"Sender, which a mailing list adds", "Sender: list@lists.example", true},
		{"Cc where there was none", "Cc: mallory@attacker.example", false},
		{"Content-Transfer-Encoding where there was none", "Content-Transfer-Encoding: base64", false},
		{"a second From", "From: Mallory <mallory@attacker.example>", false},
		{"a second From spelled with a space", "From : Mallory <mallory@attacker.example>", false},
		{"a second To", "To: carol@example.org", false},
		{"a second Subject", "Subject: Pay this one instead", false},
		{"a second Date", "Date: Fri, 02 Jan 2026 00:00:00 +0000", false},
		{"a second Message-ID", "Message-ID: <2@attacker.example>", false},
		{"a second Content-Type", "Content-Type: text/html", false},
		{"a trace field", "Received: from relay.example.net by mx.example.org; Thu, 01 Jan 2026 00:00:01 +0000", true},
		{"a field that is not covered", "X-Spam-Flag: NO", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			altered := append([]byte(tt.added+"\r\n"), signed...)
			if got := dkimVerifies(t, altered, pub); got != tt.valid {
				t.Errorf("signature valid = %v after adding %q, want %v", got, tt.added, tt.valid)
			}
		})
	}
}

// TestDKIMSignatureWithRepeatedField signs a message that already repeats a
// field: every instance is signed, and one more still breaks the signature.
func TestDKIMSignatureWithRepeatedField(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	signer := NewDKIMSignerFromKey("test", "example.com", priv)

	msg := []byte("From: alice@example.com\r\nTo: bob@example.org\r\nTo: dave@example.org\r\n" +
		"Subject: test\r\n\r\nHello\r\n")
	signed, err := signer.Sign(msg)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !dkimVerifies(t, signed, pub) {
		t.Fatal("the signed message does not verify as sent")
	}
	if h := dkimTag(dkimSignatureHeader(t, string(signed)), "h="); !strings.Contains(h, ":to:to:to:cc:") {
		t.Errorf("h= should list To three times, got h=%s", h)
	}

	altered := append([]byte("To: carol@example.org\r\n"), signed...)
	if dkimVerifies(t, altered, pub) {
		t.Error("signature still valid after a third To was added")
	}
	withoutTop := bytes.Replace(signed, []byte("To: bob@example.org\r\n"), nil, 1)
	if dkimVerifies(t, withoutTop, pub) {
		t.Error("signature still valid after the upper To was removed")
	}
}

// TestDKIMSignatureOverInstanceBound checks that a field repeated more often
// than dkimMaxSignedInstances still gives a signature that verifies.
func TestDKIMSignatureOverInstanceBound(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	signer := NewDKIMSignerFromKey("test", "example.com", priv)

	msg := []byte("From: alice@example.com\r\n" +
		strings.Repeat("Cc: dave@example.org\r\n", dkimMaxSignedInstances+3) +
		"Subject: test\r\n\r\nHello\r\n")
	signed, err := signer.Sign(msg)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !dkimVerifies(t, signed, pub) {
		t.Error("the signed message does not verify as sent")
	}
}
