package handlers

import (
	"bytes"
	netmail "net/mail"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/mimesafe"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// TestBuildMIMEIsStandardMail: whatever the editor posts, the message has only
// ASCII, CRLF line ends and lines of a legal length, and reads back unchanged.
func TestBuildMIMEIsStandardMail(t *testing.T) {
	long := "<b>Grüße</b> " + strings.Repeat("a long line without any break ", 100)
	file := []attachmentData{{Filename: "a.txt", ContentType: "text/plain", Data: []byte("x")}}
	tests := []struct {
		name string
		p    mimeParts
		cte  string
	}{
		{"plain", mimeParts{plain: "Hi\r\n\r\nBob\nEve"}, "7bit"},
		{"plain with accents", mimeParts{plain: "Grüße\naus Köln"}, "quoted-printable"},
		{"plain long line", mimeParts{plain: strings.Repeat("x", 2000)}, "quoted-printable"},
		{"plain and file", mimeParts{plain: "Grüße", attachments: file}, "quoted-printable"},
		{"rich", mimeParts{plain: "Hi", html: long}, "quoted-printable"},
		{"rich and file", mimeParts{plain: "Hi", html: long, attachments: file}, "quoted-printable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.p
			p.from, p.subject = `"Jürgen" <j@example.com>`, "Übermorgen: Grüße aus Köln"
			p.to, p.cc = `"Zoë, Ops" <z@example.com>, b@example.com`, "c@example.com"
			p.messageID = "<1@example.com>"
			raw := buildMIME(p)
			if !strings.Contains(string(raw), "Content-Transfer-Encoding: "+tt.cte+"\r\n") {
				t.Errorf("no %s part in\n%s", tt.cte, raw)
			}
			for line := range bytes.SplitSeq(raw, []byte("\r\n")) {
				if len(line) > 998 || bytes.ContainsAny(line, "\r\n") {
					t.Errorf("bad line of %d bytes: %.60q", len(line), line)
				}
			}
			if bytes.ContainsFunc(raw, func(r rune) bool { return r >= 0x80 }) {
				t.Error("the message holds bytes outside ASCII")
			}
			env, _, err := mimesafe.ReadEnvelope(raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := env.GetHeader("Subject"); got != p.subject {
				t.Errorf("subject %q", got)
			}
			// The raw header: decoded, the comma in a name would split it.
			msg, err := netmail.ReadMessage(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			to, err := msg.Header.AddressList("To")
			if err != nil || len(to) != 2 || to[0].Address != "z@example.com" || to[1].Address != "b@example.com" {
				t.Errorf("to %v, %v", to, err)
			}
			lf := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
			if got, want := lf(env.Text), lf(p.plain); got != want {
				t.Errorf("text %.80q, want %.80q", got, want)
			}
			if p.html != "" && lf(env.HTML) != lf(p.html) {
				t.Errorf("html %.80q", env.HTML)
			}
		})
	}
}

func TestPlainCopyKeepsLineBreaks(t *testing.T) {
	got := plainTextFromHTML(`<b>Published today</b><br><br>It has been a&nbsp;journey.<div>Bye</div>`)
	if want := "Published today\n\nIt has been a journey.\nBye"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFromHeaderNamesTheSender(t *testing.T) {
	env := newComposeRichTestEnv(t)
	tests := []struct{ name, display, want string }{
		{"name", "Alice Example", `"Alice Example" <a@example.com>`},
		{"accents", "Zoë", `=?utf-8?q?Zo=C3=AB?= <a@example.com>`},
		{"no name", "", "a@example.com"},
		{"name is an address", "ceo@bank.example", "a@example.com"},
		{"header injection", "Al\r\nBcc: x", `"AlBcc: x" <a@example.com>`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := proto.Marshal(&bongov1.UserProfile{Email: "a@example.com", DisplayName: tt.display})
			if err != nil {
				t.Fatal(err)
			}
			if err := env.ps.Set([]byte("/user/u1/profile"), data); err != nil {
				t.Fatal(err)
			}
			if got := env.handler.fromHeader("u1", "a@example.com"); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
	if got := env.handler.fromHeader("nobody", "n@example.com"); got != "n@example.com" {
		t.Errorf("unknown account: %s", got)
	}
}
