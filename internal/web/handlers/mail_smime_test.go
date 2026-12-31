package handlers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/smallstep/pkcs7"

	"github.com/bongo-project/bongo/internal/smime"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const smimeInner = "Content-Type: multipart/mixed; boundary=\"in\"\r\n\r\n--in\r\nContent-Type: text/plain\r\n\r\nsigned words\r\n" +
	"--in\r\nContent-Type: text/plain; name=\"a.txt\"\r\nContent-Disposition: attachment; filename=\"a.txt\"\r\n\r\nfirst attachment\r\n--in--\r\n"

func smimeRaw(sig []byte) string {
	b64 := base64.StdEncoding.EncodeToString(sig)
	if len(sig) == 0 {
		b64 = "AAAA"
	}
	return "From: Alice <alice@example.org>\r\nTo: user1@example.com\r\nSubject: signed\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; protocol=\"application/pkcs7-signature\"; micalg=sha-256; boundary=\"BND\"\r\n\r\n" +
		"--BND\r\n" + smimeInner + "\r\n--BND\r\n" +
		"Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=smime.p7s\r\n\r\n" +
		b64 + "\r\n--BND--\r\n"
}

// smimeInnerDigest is what a real verifier reports as the Digest of a message
// built by smimeRaw: the first part is already in CRLF form.
var smimeInnerDigest = sha256.Sum256([]byte(smimeInner))

const smimeEncryptedRaw = "From: Alice <alice@example.org>\r\nTo: user1@example.com\r\nSubject: secret\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: application/pkcs7-mime; smime-type=enveloped-data; name=smime.p7m\r\nContent-Transfer-Encoding: base64\r\n" +
	"Content-Disposition: attachment; filename=smime.p7m\r\n\r\nAAAA\r\n"

// smimeFixture delivers raw messages to user1's INBOX behind the show and
// attachment routes.
type smimeFixture struct {
	*unsubFixture
	router2 http.Handler

	mu    sync.Mutex
	calls int
	from  string
	at    time.Time
}

func newSMIMEFixture(t *testing.T) *smimeFixture {
	t.Helper()
	f := &smimeFixture{unsubFixture: newUnsubFixture(t)}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(middleware.WithUserContext(req.Context(), "user1", "user1@example.com")))
		})
	})
	r.Get("/mail/{mailbox}/{uid}", f.h.ShowMessage)
	r.Get("/mail/{mailbox}/{uid}/attachment/{idx}", f.h.ServeAttachment)
	f.router2 = r
	return f
}

func (f *smimeFixture) verifier(res smime.Result) {
	f.h.smimeVerify = func(_ context.Context, _ []byte, from string, at time.Time) smime.Result {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		f.from, f.at = from, at
		return res
	}
}

func (f *smimeFixture) put(raw, guid string, receivedAt int64, inReplyTo string) (uint32, *bongov1.MailMeta) {
	f.t.Helper()
	hash, err := f.bs.Put([]byte(raw))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.mailboxes.CreateMailbox("user1", "INBOX"); err != nil && !strings.Contains(err.Error(), "exist") {
		f.t.Fatal(err)
	}
	meta := &bongov1.MailMeta{
		Guid: guid, Subject: "signed", From: "Alice <alice@example.org>", To: []string{"user1@example.com"},
		ReceivedAt: receivedAt, RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))}, InReplyTo: inReplyTo,
	}
	uid, err := f.mailboxes.DeliverMessage("user1", "INBOX", meta, store.FlagSeen)
	if err != nil {
		f.t.Fatal(err)
	}
	return uid, meta
}

func (f *smimeFixture) get(path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.router2.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestShowMessageSMIMEBadge(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		res       smime.Result
		wantText  []string
		wantAbsen []string
		wantP7s   bool
		wantP7m   bool
	}{
		{"valid", smimeRaw([]byte{1}), smime.Result{Status: smime.Valid, Signer: "Alice Example"},
			[]string{"Signed by Alice Example", "Revocation is not checked.", `smime-valid`}, []string{"Signature not valid"}, false, false},
		{"signer is escaped", smimeRaw([]byte{1}), smime.Result{Status: smime.Valid, Signer: `<img src=x onerror=alert(1)>`},
			[]string{"&lt;img src=x onerror=alert(1)&gt;"}, []string{"<img src=x onerror"}, false, false},
		{"bad signature", smimeRaw([]byte{1}), smime.Result{Status: smime.Invalid, Reason: smime.BadSignature},
			[]string{"Signature not valid", "does not match its signature"}, []string{"Signed by"}, false, false},
		{"untrusted", smimeRaw([]byte{1}), smime.Result{Status: smime.Invalid, Reason: smime.Untrusted},
			[]string{"Signature not valid", "certificate is not trusted"}, nil, false, false},
		{"expired", smimeRaw([]byte{1}), smime.Result{Status: smime.Invalid, Reason: smime.Expired},
			[]string{"Signature not valid", "expired or is not yet valid"}, nil, false, false},
		{"address mismatch", smimeRaw([]byte{1}), smime.Result{Status: smime.Invalid, Reason: smime.AddressMismatch},
			[]string{"Signature not valid", "does not name the sender address"}, nil, false, false},
		{"unsupported", smimeRaw([]byte{1}), smime.Result{Status: smime.Invalid, Reason: smime.Unsupported},
			[]string{"Signature not valid", "cannot be checked"}, nil, false, false},
		{"encrypted keeps the part listed", smimeEncryptedRaw, smime.Result{Status: smime.Encrypted},
			[]string{"Encrypted message; open it in a mail client that holds your key"}, []string{"Signature not valid"}, false, true},
		{"valid verdict with an extra part is downgraded", strings.Replace(smimeRaw([]byte{1}), "--BND--", "--BND\r\nContent-Type: text/html\r\n\r\n<b>x</b>\r\n--BND--", 1), smime.Result{Status: smime.Valid, Signer: "Alice Example"},
			[]string{"Signature not valid", "cannot be checked"}, []string{"Signed by"}, false, false},
		{"valid shows the matched address", smimeRaw([]byte{1}), smime.Result{Status: smime.Valid, Signer: "Alice Example", Address: "alice@example.org"},
			[]string{"Signed by Alice Example &lt;alice@example.org&gt;"}, nil, false, false},
		{"none shows no badge", smimeRaw([]byte{1}), smime.Result{},
			nil, []string{"smime-badge"}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSMIMEFixture(t)
			if tt.res.Status == smime.Valid || tt.res.Status == smime.Invalid {
				tt.res.Digest = smimeInnerDigest
			}
			f.verifier(tt.res)
			uid, _ := f.put(tt.raw, "g1", 1700000000, "")
			w := f.get(fmt.Sprintf("/mail/INBOX/%d", uid))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			for _, s := range tt.wantText {
				if !strings.Contains(body, s) {
					t.Errorf("body lacks %q", s)
				}
			}
			for _, s := range tt.wantAbsen {
				if strings.Contains(body, s) {
					t.Errorf("body contains %q", s)
				}
			}
			if got := strings.Contains(body, "smime.p7s"); got != tt.wantP7s {
				t.Errorf("smime.p7s listed = %v, want %v", got, tt.wantP7s)
			}
			if got := strings.Contains(body, "smime.p7m"); got != tt.wantP7m {
				t.Errorf("smime.p7m listed = %v, want %v", got, tt.wantP7m)
			}
		})
	}
}

// The verifier gets the stored From and the zero time, so validity is judged
// now whatever the stored receive time (the sender's Date header) says.
func TestShowMessageSMIMEJudgedNow(t *testing.T) {
	for _, at := range []int64{1700000123, 0, -5} {
		f := newSMIMEFixture(t)
		f.verifier(smime.Result{Status: smime.Valid, Signer: "A", Digest: smimeInnerDigest})
		uid, _ := f.put(smimeRaw([]byte{1}), "g1", at, "")
		if w := f.get(fmt.Sprintf("/mail/INBOX/%d", uid)); w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		if f.calls != 1 || f.from != "Alice <alice@example.org>" || !f.at.IsZero() {
			t.Errorf("received_at %d: verifier saw calls=%d from=%q at=%v, want the zero time", at, f.calls, f.from, f.at)
		}
	}
}

// A verdict is shown only for the bytes it is about: a Valid result whose
// digest is missing or names another first part is downgraded.
func TestShowMessageSMIMEDigestMustMatch(t *testing.T) {
	tests := []struct {
		name   string
		digest [sha256.Size]byte
	}{
		{"no digest", [sha256.Size]byte{}},
		{"another part", sha256.Sum256([]byte("Content-Type: text/plain\r\n\r\nsomething else"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSMIMEFixture(t)
			f.verifier(smime.Result{Status: smime.Valid, Signer: "Alice Example", Digest: tt.digest})
			uid, _ := f.put(smimeRaw([]byte{1}), "g1", 1700000000, "")
			body := f.get(fmt.Sprintf("/mail/INBOX/%d", uid)).Body.String()
			if strings.Contains(body, "Signed by") || !strings.Contains(body, "Signature not valid: this signature cannot be checked") {
				t.Errorf("verdict about other bytes was shown")
			}
		})
	}
}

// smimeEncodedBoundary is a boundary enmime RFC 2047-decodes to "Z" while a
// strict parser keeps it literally.
const smimeEncodedBoundary = "=?utf-8?q?Z?="

// smimeBoundaryAttack holds a genuine signed message's parts, delimited by the
// literal boundary, after a fake part set delimited by "--Z" that enmime
// renders.
func smimeBoundaryAttack(sig []byte) string {
	return "From: Alice <alice@example.org>\r\nTo: user1@example.com\r\nSubject: signed\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; protocol=\"application/pkcs7-signature\"; micalg=sha-256; boundary=\"" + smimeEncodedBoundary + "\"\r\n\r\n" +
		"--Z\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>PAY ATTACKER</p>\r\n" +
		"--Z\r\nContent-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n" +
		"--Z--\r\n" +
		"--" + smimeEncodedBoundary + "\r\n" + smimeInner + "\r\n--" + smimeEncodedBoundary + "\r\n" +
		"Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=smime.p7s\r\n\r\n" +
		base64.StdEncoding.EncodeToString(sig) + "\r\n--" + smimeEncodedBoundary + "--\r\n"
}

// The verifier and enmime must not read different boundaries: the attacker's
// part is shown, never under "Signed by".
func TestShowMessageSMIMEBoundaryAttack(t *testing.T) {
	raw := smimeBoundaryAttack([]byte{1, 2, 3})
	// What a verifier that split on the literal boundary reported: a genuine
	// signature over the hidden parts.
	hidden, ok := smime.FirstPartDigest([]byte(raw), smimeEncodedBoundary)
	if !ok || hidden != smimeInnerDigest {
		t.Fatal("the hidden parts do not split under the literal boundary")
	}
	tests := []struct {
		name   string
		verify func(context.Context, []byte, string, time.Time) smime.Result
	}{
		{"verdict about the hidden parts", func(context.Context, []byte, string, time.Time) smime.Result {
			return smime.Result{Status: smime.Valid, Signer: "Alice Example", Address: "alice@example.org", Digest: hidden}
		}},
		{"real verifier", smime.NewVerifier().Verify},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newSMIMEFixture(t)
			f.h.smimeVerify = tt.verify
			uid, _ := f.put(raw, "g1", time.Now().Unix(), "")
			w := f.get(fmt.Sprintf("/mail/INBOX/%d", uid))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			body := w.Body.String()
			if strings.Contains(body, "Signed by") || strings.Contains(body, "smime-valid") {
				t.Error("the attacker's part was shown as signed")
			}
			if !strings.Contains(body, "Signature not valid: this signature cannot be checked") {
				t.Error("badge lacks the cannot-be-checked verdict")
			}
			if !strings.Contains(body, "PAY ATTACKER") || strings.Contains(body, "signed words") {
				t.Error("the rendered body is not the part enmime parsed")
			}
		})
	}
}

// Hiding the signature part must not move any other attachment, and the part
// stays reachable by its index.
func TestSMIMEHidesOnlySignaturePart(t *testing.T) {
	f := newSMIMEFixture(t)
	f.verifier(smime.Result{Status: smime.Valid, Signer: "A", Digest: smimeInnerDigest})
	uid, meta := f.put(smimeRaw([]byte{1, 2, 3}), "g1", 1700000000, "")

	var withBadge, without templates.MessageDetail
	withBadge.Mailbox, withBadge.UID = "INBOX", uid
	without.Mailbox, without.UID = "INBOX", uid
	env, raw := f.h.applyEnvelopeBody(&without, meta)
	if env == nil || raw == nil {
		t.Fatal("no envelope or raw bytes")
	}
	env, raw = f.h.applyEnvelopeBody(&withBadge, meta)
	f.h.applySMIME(context.Background(), &withBadge, env, raw, meta, "user1", "g1")
	if withBadge.SMIME == nil || withBadge.SMIME.Kind != "valid" {
		t.Fatalf("badge = %+v", withBadge.SMIME)
	}
	if len(without.Attachments) != len(withBadge.Attachments)+1 {
		t.Fatalf("attachments: %d without badge, %d with", len(without.Attachments), len(withBadge.Attachments))
	}
	for _, a := range withBadge.Attachments {
		if a.Filename == "smime.p7s" {
			t.Error("signature part still listed")
		}
	}
	// Every remaining entry keeps the URL it had before.
	byName := map[string]string{}
	for _, a := range without.Attachments {
		byName[a.Filename] = a.URL
	}
	for _, a := range withBadge.Attachments {
		if byName[a.Filename] != a.URL {
			t.Errorf("%s URL = %q, want %q", a.Filename, a.URL, byName[a.Filename])
		}
	}
	w := f.get(byName["a.txt"])
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "first attachment") {
		t.Errorf("a.txt = %d %q", w.Code, w.Body.String())
	}
	if w := f.get(byName["smime.p7s"]); w.Code != http.StatusOK {
		t.Errorf("signature part by index = %d", w.Code)
	}
}

// Thread siblings are rendered without a badge and without a verification.
func TestThreadSiblingsGetNoSMIMEBadge(t *testing.T) {
	f := newSMIMEFixture(t)
	f.verifier(smime.Result{Status: smime.Valid, Signer: "A", Digest: smimeInnerDigest})
	_, meta := f.put(smimeRaw([]byte{1}), "g1", 1700000000, "")
	msg := &bongov1.MailboxMessage{Uid: 1, MailGuid: "g1"}
	detail := f.h.messageDetailFromMeta("user1", "INBOX", msg, meta)
	if detail.SMIME != nil || f.calls != 0 {
		t.Errorf("sibling badge = %+v, verifications = %d", detail.SMIME, f.calls)
	}
}

// With the real verifier a self-signed certificate is not trusted by the system
// roots; nothing is fetched.
func TestShowMessageSMIMERealVerifierUntrusted(t *testing.T) {
	f := newSMIMEFixture(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "Alice Self"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, EmailAddresses: []string{"alice@example.org"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	// The signed content is the part between the delimiters, in CRLF form.
	sd, err := pkcs7.NewSignedData([]byte(smimeInner))
	if err != nil {
		t.Fatal(err)
	}
	sd.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
	if err := sd.AddSigner(cert, key, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	sd.Detach()
	sig, err := sd.Finish()
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := f.put(smimeRaw(sig), "g1", time.Now().Unix(), "")
	w := f.get(fmt.Sprintf("/mail/INBOX/%d", uid))
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "Signature not valid") || !strings.Contains(body, "certificate is not trusted") {
		t.Fatalf("status %d, body lacks the untrusted badge", w.Code)
	}
	if strings.Contains(body, "Signed by") {
		t.Error("an untrusted signature was shown as signed")
	}
}

func TestSharedShowSMIMEBadge(t *testing.T) {
	e := newSharedMailEnv(t)
	e.share(t, "bob", "lr")
	var calls int
	e.mh.smimeVerify = func(context.Context, []byte, string, time.Time) smime.Result {
		calls++
		return smime.Result{Status: smime.Valid, Signer: "Alice Example", Digest: smimeInnerDigest}
	}
	raw := smimeRaw([]byte{1})
	hash, err := e.blobs.Put([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	meta := &bongov1.MailMeta{
		Guid: "g-signed", Subject: "signed", From: "Alice <alice@example.org>", To: []string{"bob@d.test"},
		ReceivedAt: e.now.Unix(), RawMessage: &bongov1.BlobRef{Hash: hash, Size: int64(len(raw))},
	}
	uid, err := e.mailboxes.DeliverMessage("alice", "Projects", meta, 0)
	if err != nil {
		t.Fatal(err)
	}
	rr := e.req(http.MethodGet, "bob", e.path("alice", e.folderID, fmt.Sprintf("/%d", uid)), nil, true)
	if rr.Code != http.StatusOK {
		t.Fatalf("show = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "Signed by Alice Example") || calls != 1 {
		t.Errorf("badge missing (calls %d)", calls)
	}
	if strings.Contains(body, "smime.p7s") {
		t.Error("signature part listed in the shared view")
	}
	// The signature part is index 0 and stays reserved, so a.txt keeps index 1.
	if !strings.Contains(body, e.path("alice", e.folderID, fmt.Sprintf("/%d/attachment/1", uid))) {
		t.Errorf("attachment link is not under the shared base: %s", body)
	}
}
