package handlers

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/smallstep/pkcs7"

	"github.com/bongo-project/bongo/internal/smime"
)

// smimeVerifierWithRoots is smime's unexported test seam, a verifier that
// trusts only the given pool. It is reached by linkname so the seam never has
// to be part of the package's API, where configuration could reach it.
//
//go:linkname smimeVerifierWithRoots github.com/bongo-project/bongo/internal/smime.newVerifierWithRoots
func smimeVerifierWithRoots(roots *x509.CertPool) *smime.Verifier

// smimePKI is a test root and a leaf for alice@example.org under it.
type smimePKI struct {
	pool *x509.CertPool
	leaf *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newSMIMEPKI(t *testing.T) smimePKI {
	t.Helper()
	return newSMIMEPKIWith(t, "Alice Example", time.Now().Add(-24*time.Hour), time.Now().Add(24*time.Hour))
}

// newSMIMEPKIWith issues the alice@example.org leaf with the given common name
// and validity.
func newSMIMEPKIWith(t *testing.T, cn string, notBefore, notAfter time.Time) smimePKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Root"},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn},
		NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
		EmailAddresses: []string{"alice@example.org"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return smimePKI{pool: pool, leaf: leaf, key: key}
}

func (p smimePKI) sign(t *testing.T, content string) []byte {
	t.Helper()
	sd, err := pkcs7.NewSignedData([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	sd.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
	if err := sd.AddSigner(p.leaf, p.key, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	sd.Detach()
	der, err := sd.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return der
}

const smimeTrustedSigned = "Content-Type: text/plain; charset=utf-8\r\n\r\nHi, see you Tuesday.\r\n"

func smimeTrustedHeader() string {
	return "From: Alice <alice@example.org>\r\nTo: user1@example.com\r\nSubject: signed\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; protocol=\"application/pkcs7-signature\"; micalg=sha-256; boundary=\"BND\"\r\n\r\n"
}

// signWithoutAttr signs content with no signed attributes, so there is no
// signing time the library could check against the certificate.
func (p smimePKI) signWithoutAttr(t *testing.T, content string) []byte {
	t.Helper()
	sd, err := pkcs7.NewSignedData([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	sd.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
	if err := sd.SignWithoutAttr(p.leaf, p.key, pkcs7.SignerInfoConfig{}); err != nil {
		t.Fatal(err)
	}
	sd.Detach()
	der, err := sd.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// showTrusted stores raw and renders it with a verifier that trusts pki's root.
func showTrusted(t *testing.T, pki smimePKI, raw, guid string) string {
	t.Helper()
	return showTrustedAt(t, pki, raw, guid, time.Now().Unix())
}

// showTrustedAt is showTrusted with the stored receive time (the Date header
// after delivery) set to receivedAt.
func showTrustedAt(t *testing.T, pki smimePKI, raw, guid string, receivedAt int64) string {
	t.Helper()
	f := newSMIMEFixture(t)
	f.h.smimeVerify = smimeVerifierWithRoots(pki.pool).Verify
	uid, _ := f.put(raw, guid, receivedAt, "")
	w := f.get(fmt.Sprintf("/mail/INBOX/%d", uid))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	return w.Body.String()
}

// A genuine signed message from a trusted root shows the badge end to end.
func TestShowMessageSMIMETrustedValid(t *testing.T) {
	pki := newSMIMEPKI(t)
	raw := smimeTrustedHeader() + "--BND\r\n" + smimeTrustedSigned + "\r\n--BND\r\n" +
		"Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=smime.p7s\r\n\r\n" +
		base64.StdEncoding.EncodeToString(pki.sign(t, smimeTrustedSigned)) + "\r\n--BND--\r\n"
	body := showTrusted(t, pki, raw, "g-genuine")
	for _, want := range []string{"Signed by Alice Example &lt;alice@example.org&gt;", "smime-valid", "see you Tuesday"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, "smime.p7s") {
		t.Error("signature part listed under a valid badge")
	}
}

// A genuine signature whose part also gives enmime a boundary, so children
// after the DER (an HTML body, a PDF) would be shown, never gets the badge.
func TestShowMessageSMIMESignaturePartWithChildren(t *testing.T) {
	pki := newSMIMEPKI(t)
	sig := string(pki.sign(t, smimeTrustedSigned))
	tests := []struct {
		name    string
		sigPart string
		evil    []string
	}{
		{
			"binary part declaring a boundary",
			"Content-Type: application/pkcs7-signature; name=smime.p7s; boundary=\"Z\"\r\nContent-Transfer-Encoding: binary\r\nContent-Disposition: attachment; filename=smime.p7s\r\n\r\n" +
				sig + "\r\n--Z\r\nContent-Type: text/html\r\n\r\n<h1>EVILHTML wire 10000 EUR to NL00EVIL</h1>\r\n" +
				"--Z\r\nContent-Type: text/plain\r\n\r\nEVILTEXT appended\r\n" +
				"--Z\r\nContent-Type: application/pdf; name=evil.pdf\r\nContent-Disposition: attachment; filename=\"evilinvoice.pdf\"\r\n\r\nEVILPDF\r\n--Z--\r\n",
			[]string{"EVILHTML", "evilinvoice.pdf"},
		},
		{
			"boundary hidden from Go's header parser",
			"Content-Type: application/pkcs7-signature; name=smime.p7s;\r\n;boundary=\"Z\"\r\n\r\n" +
				sig + "\r\n--Z\r\nContent-Type: text/html\r\n\r\n<h1>EVILHTML3</h1>\r\n--Z--\r\n",
			[]string{"EVILHTML3"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := smimeTrustedHeader() + "--BND\r\n" + smimeTrustedSigned + "\r\n--BND\r\n" + tc.sigPart + "\r\n--BND--\r\n"
			body := showTrusted(t, pki, raw, "g-attack")
			if strings.Contains(body, "Signed by") || strings.Contains(body, "smime-valid") {
				t.Error("the attacker's parts were shown as signed")
			}
			if !strings.Contains(body, "Signature not valid: this signature cannot be checked") {
				t.Error("badge lacks the cannot-be-checked verdict")
			}
			// The page still shows what enmime parsed, now without a badge
			// vouching for it.
			for _, e := range tc.evil {
				if !strings.Contains(body, e) {
					t.Errorf("rendered body lacks %q: the attack no longer reaches the page", e)
				}
			}
		})
	}
}

// Root headers with a line Go's parser stops at but enmime folds in never get
// the badge, whatever boundary each parser ends up with.
func TestShowMessageSMIMEMalformedRootHeader(t *testing.T) {
	pki := newSMIMEPKI(t)
	sig := base64.StdEncoding.EncodeToString(pki.sign(t, smimeTrustedSigned))
	for _, extra := range []string{"; boundary=\"Z\"", ";boundary=Z", "x; boundary=\"Z\""} {
		raw := strings.Replace(smimeTrustedHeader(), "boundary=\"BND\"\r\n", "boundary=\"BND\"\r\n"+extra+"\r\n", 1) +
			"--BND\r\n" + smimeTrustedSigned + "\r\n--BND\r\n" +
			"Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\n\r\n" + sig + "\r\n--BND--\r\n"
		if body := showTrusted(t, pki, raw, "g-root"); strings.Contains(body, "Signed by") || strings.Contains(body, "smime-valid") {
			t.Errorf("%q: shown as signed", extra)
		}
	}
}

// The handler's own tree check, without the verifier's refusal: a Valid
// verdict about the right first part is still not shown when the signature
// part has children or a boundary, or when any shown part lies outside the
// first child.
func TestSMIMESignedShapeRefusesPartsOutsideTheSignedPart(t *testing.T) {
	sigLeaf := "Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n"
	tests := []struct {
		name    string
		sigPart string
		want    bool
	}{
		{"signature leaf", sigLeaf, true},
		{"signature with children", "Content-Type: application/pkcs7-signature; name=smime.p7s; boundary=\"Z\"\r\n\r\nAAAA\r\n--Z\r\nContent-Type: text/html\r\n\r\n<h1>EVIL</h1>\r\n--Z--\r\n", false},
		{"signature with a boundary and no children", "Content-Type: application/pkcs7-signature; name=smime.p7s; boundary=\"Z\"\r\nContent-Transfer-Encoding: base64\r\n\r\nAAAA\r\n", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw := smimeTrustedHeader() + "--BND\r\n" + smimeTrustedSigned + "\r\n--BND\r\n" + tc.sigPart + "\r\n--BND--\r\n"
			digest, ok := smime.FirstPartDigest([]byte(raw), "BND")
			if !ok {
				t.Fatal("first part not found")
			}
			f := newSMIMEFixture(t)
			f.verifier(smime.Result{Status: smime.Valid, Signer: "Alice Example", Digest: digest})
			uid, _ := f.put(raw, "g-shape", time.Now().Unix(), "")
			body := f.get(fmt.Sprintf("/mail/INBOX/%d", uid)).Body.String()
			if got := strings.Contains(body, "Signed by"); got != tc.want {
				t.Errorf("Signed by shown = %v, want %v", got, tc.want)
			}
		})
	}
}

// smimeWrap is base64 in 76-character lines, as clients send it.
func smimeWrap(b []byte) string {
	s := base64.StdEncoding.EncodeToString(b)
	var out strings.Builder
	for len(s) > 76 {
		out.WriteString(s[:76] + "\r\n")
		s = s[76:]
	}
	return out.String() + s + "\r\n"
}

// smimeNSSStyle rewrites the outer three levels of a DER signature into the
// indefinite-length BER that NSS (Thunderbird) sends.
func smimeNSSStyle(t *testing.T, der []byte) []byte {
	t.Helper()
	var ci, oid, explicit, sd asn1.RawValue
	if _, err := asn1.Unmarshal(der, &ci); err != nil {
		t.Fatal(err)
	}
	rest, err := asn1.Unmarshal(ci.Bytes, &oid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asn1.Unmarshal(rest, &explicit); err != nil {
		t.Fatal(err)
	}
	if _, err := asn1.Unmarshal(explicit.Bytes, &sd); err != nil {
		t.Fatal(err)
	}
	out := append([]byte{0x30, 0x80}, oid.FullBytes...)
	out = append(out, 0xA0, 0x80, 0x30, 0x80)
	out = append(out, sd.Bytes...)
	return append(out, 0, 0, 0, 0, 0, 0)
}

// Signed messages laid out as Thunderbird (BER signature), Apple Mail and
// Outlook send them show the badge over a multipart/alternative body.
func TestShowMessageSMIMEClientFormats(t *testing.T) {
	pki := newSMIMEPKI(t)
	content := "Content-Type: multipart/alternative;\r\n boundary=\"inner-ALT\"\r\n\r\n--inner-ALT\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nHi, see you Tuesday=2E\r\n--inner-ALT\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hi, see you Tuesday.</p>\r\n--inner-ALT--\r\n"
	sig := pki.sign(t, content)
	ber := smimeNSSStyle(t, sig)
	if got := base64.StdEncoding.EncodeToString(ber)[:28]; got != "MIAGCSqGSIb3DQEHAqCAMIACAQEx" {
		t.Fatalf("NSS-style prefix = %s", got)
	}
	tb := "------------ms010203040506070809000102"
	thunderbird := "From: Alice <alice@example.org>\r\nTo: user1@example.com\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/signed; protocol=\"application/pkcs7-signature\"; micalg=sha-256;\r\n boundary=\"" + tb + "\"\r\n\r\n" +
		"This is a cryptographically signed message in MIME format.\r\n\r\n--" + tb + "\r\n" + content + "\r\n--" + tb + "\r\n" +
		"Content-Type: application/pkcs7-signature; name=\"smime.p7s\"\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=\"smime.p7s\"\r\nContent-Description: S/MIME Cryptographic Signature\r\n\r\n" + smimeWrap(ber) + "\r\n--" + tb + "--\r\n\r\n"
	ab := "Apple-Mail=_1B2C3D4E-5F60-7182-93A4-B5C6D7E8F901"
	apple := "From: Alice <alice@example.org>\r\nContent-Type: multipart/signed;\r\n\tboundary=\"" + ab + "\";\r\n\tprotocol=\"application/pkcs7-signature\";\r\n\tmicalg=sha-256\r\nMime-Version: 1.0\r\n\r\n\r\n--" + ab + "\r\n" + content + "\r\n--" + ab + "\r\n" +
		"Content-Disposition: attachment;\r\n\tfilename=smime.p7s\r\nContent-Type: application/pkcs7-signature;\r\n\tname=smime.p7s\r\nContent-Transfer-Encoding: base64\r\n\r\n" + smimeWrap(sig) + "\r\n--" + ab + "--\r\n"
	ob := "----=_NextPart_000_0007_01DA1234.56789ABC"
	outlook := "From: \"Alice\" <alice@example.org>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/signed;\r\n\tprotocol=\"application/x-pkcs7-signature\";\r\n\tmicalg=2.16.840.1.101.3.4.2.1;\r\n\tboundary=\"" + ob + "\"\r\n\r\nThis is a multipart message in MIME format.\r\n\r\n--" + ob + "\r\n" + content + "\r\n--" + ob + "\r\n" +
		"Content-Type: application/x-pkcs7-signature;\r\n\tname=\"smime.p7s\"\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment;\r\n\tfilename=\"smime.p7s\"\r\n\r\n" + smimeWrap(sig) + "\r\n--" + ob + "--\r\n\r\n"
	for name, raw := range map[string]string{
		"thunderbird BER":    thunderbird,
		"thunderbird BER LF": strings.ReplaceAll(thunderbird, "\r\n", "\n"),
		"apple":              apple,
		"outlook":            outlook,
	} {
		t.Run(name, func(t *testing.T) {
			body := showTrusted(t, pki, raw, "g-client")
			if !strings.Contains(body, "Signed by Alice Example &lt;alice@example.org&gt;") || !strings.Contains(body, "smime-valid") {
				t.Error("no valid badge")
			}
			if !strings.Contains(body, "see you Tuesday") {
				t.Error("signed body not shown")
			}
			if strings.Contains(body, "smime.p7s") {
				t.Error("signature part listed under a valid badge")
			}
		})
	}
}

// Validity is judged when the message is shown. A certificate that expired
// before today does not verify because the sender backdated the Date header,
// which delivery stores as the receive time.
func TestShowMessageSMIMEBackdatedDateIsExpired(t *testing.T) {
	now := time.Now()
	pki := newSMIMEPKIWith(t, "Alice Example", now.Add(-40*time.Hour), now.Add(-20*time.Hour))
	raw := smimeTrustedHeader() + "--BND\r\n" + smimeTrustedSigned + "\r\n--BND\r\n" +
		"Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		smimeWrap(pki.signWithoutAttr(t, smimeTrustedSigned)) + "\r\n--BND--\r\n"
	body := showTrustedAt(t, pki, raw, "g-backdated", now.Add(-30*time.Hour).Unix())
	if strings.Contains(body, "Signed by") || strings.Contains(body, "smime-valid") {
		t.Error("an expired certificate verified at the backdated Date")
	}
	if !strings.Contains(body, "expired or is not yet valid") {
		t.Error("badge lacks the expired reason")
	}
}

// A certificate name that looks like an address is shown without its
// address-like characters; only the matched address keeps them.
func TestShowMessageSMIMESignerNameNotAnAddress(t *testing.T) {
	pki := newSMIMEPKIWith(t, "Alice <ceo@bank.example>", time.Now().Add(-24*time.Hour), time.Now().Add(24*time.Hour))
	raw := smimeTrustedHeader() + "--BND\r\n" + smimeTrustedSigned + "\r\n--BND\r\n" +
		"Content-Type: application/pkcs7-signature; name=smime.p7s\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		smimeWrap(pki.sign(t, smimeTrustedSigned)) + "\r\n--BND--\r\n"
	body := showTrusted(t, pki, raw, "g-cn")
	if !strings.Contains(body, "Signed by Alice ceobank.example &lt;alice@example.org&gt;") {
		t.Error("badge does not show the stripped name and the matched address")
	}
	if strings.Contains(body, "ceo@bank.example") {
		t.Error("the certificate name still reads as an address")
	}
}
