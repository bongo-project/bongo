package journal

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestInspectCTE(t *testing.T) {
	long := strings.Repeat("a", 999)
	ok998 := strings.Repeat("a", 998)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain ascii", "Subject: x\r\n\r\nhello\r\n", cte7bit},
		{"eight bit", "Subject: x\r\n\r\ncaf\xc3\xa9\r\n", cte8bit},
		{"line of 998 is fine", ok998 + "\r\n", cte7bit},
		{"line of 999 is binary", long + "\r\n", cteBinary},
		{"long final line without newline", long, cteBinary},
		{"NUL is binary", "a\x00b\r\n", cteBinary},
		{"bare CR is binary", "a\rb\r\n", cteBinary},
		{"CR at the end is binary", "a\r", cteBinary},
		{"double CR is binary", "a\r\r\n", cteBinary},
		{"bare LF is accepted", "a\nb\n", cte7bit},
		{"empty", "", cte7bit},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info, err := Inspect(strings.NewReader(tc.in), "")
			if err != nil {
				t.Fatalf("Inspect: %v", err)
			}
			if info.CTE != tc.want {
				t.Errorf("CTE = %s, want %s", info.CTE, tc.want)
			}
			if info.Size != int64(len(tc.in)) {
				t.Errorf("Size = %d, want %d", info.Size, len(tc.in))
			}
		})
	}
}

func TestInspectBoundaryAcrossReads(t *testing.T) {
	const b = "bongo-journal-0123456789abcdef0123456789abcdef"
	msg := "Subject: x\r\n\r\n" + strings.Repeat("x", 100) + "--" + b + "\r\nmore"
	// One byte per read: the needle always straddles reads.
	info, err := Inspect(iotest.OneByteReader(strings.NewReader(msg)), b)
	if err != nil {
		t.Fatal(err)
	}
	if !info.BoundaryHit {
		t.Fatal("boundary in the original was not found")
	}
	info, err = Inspect(strings.NewReader(msg), "bongo-journal-ffffffffffffffffffffffffffffffff")
	if err != nil || info.BoundaryHit {
		t.Fatalf("absent boundary reported as found: %v %v", info.BoundaryHit, err)
	}
}

func TestInspectHeaderFields(t *testing.T) {
	msg := "Message-ID: <abc@x.example>\r\nSubject: Hello\r\n  folded\r\n\r\nSubject: not this\r\n"
	info, err := Inspect(strings.NewReader(msg), "")
	if err != nil {
		t.Fatal(err)
	}
	if info.Subject != "Hello folded" || info.MessageID != "<abc@x.example>" {
		t.Fatalf("subject %q id %q", info.Subject, info.MessageID)
	}
}

func TestNewBoundaryIsRandom(t *testing.T) {
	a, err := NewBoundary()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewBoundary()
	if a == b || len(a) != len("bongo-journal-")+32 {
		t.Fatalf("boundaries %q %q", a, b)
	}
}

func TestSanitizeValueStripsControlCharacters(t *testing.T) {
	got := sanitizeValue("a\r\nBcc: evil@x.example\x00\x07b\u2028c")
	if strings.ContainsAny(got, "\r\n\x00\x07\u2028") {
		t.Fatalf("control characters survived: %q", got)
	}
}

// buildAround assembles the report with original between prefix and suffix.
func buildAround(t *testing.T, in ReportInput, original string) (*Built, string) {
	t.Helper()
	b, err := BuildReport(in)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	return b, string(b.Prefix) + original + string(b.Suffix)
}

func TestBuildReportStructure(t *testing.T) {
	original := "From: a@x.example\r\nSubject: Hi\r\n\r\nbody\r\n"
	for _, cte := range []string{cte7bit, cte8bit, cteBinary} {
		t.Run(cte, func(t *testing.T) {
			info := Info{CTE: cte, Subject: "Hi", MessageID: "<m@x.example>", Size: int64(len(original))}
			in := ReportInput{
				Domain: "a.example", JournalAddress: "journal@a.example", EnvelopeSender: "alice@a.example",
				Recipients: []string{"bob@a.example", "bcc@out.example"}, Groups: []string{"team@a.example"},
				Direction: DirectionOutbound, Original: info, Boundary: "BOUNDARY123",
				Now: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC),
			}
			b, full := buildAround(t, in, original)
			msg, err := mail.ReadMessage(strings.NewReader(full))
			if err != nil {
				t.Fatalf("report does not parse: %v", err)
			}
			if got := msg.Header.Get("From"); got != "postmaster@a.example" {
				t.Errorf("From = %q", got)
			}
			if got := msg.Header.Get("To"); got != "journal@a.example" {
				t.Errorf("To = %q", got)
			}
			if got := msg.Header.Get("Subject"); got != "Journal report: Hi" {
				t.Errorf("Subject = %q", got)
			}
			if msg.Header.Get("Message-Id") != b.MessageID {
				t.Errorf("Message-ID %q != %q", msg.Header.Get("Message-Id"), b.MessageID)
			}
			_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			mr := multipart.NewReader(msg.Body, params["boundary"])
			p1, err := mr.NextRawPart()
			if err != nil {
				t.Fatal(err)
			}
			text, _ := io.ReadAll(p1)
			for _, want := range []string{"Sender: alice@a.example", "Recipients:\r\n  bob@a.example\r\n  bcc@out.example", "Groups:\r\n  team@a.example", "Message-ID: <m@x.example>", "Direction: outbound"} {
				if !strings.Contains(string(text), want) {
					t.Errorf("text part lacks %q:\n%s", want, text)
				}
			}
			p2, err := mr.NextRawPart()
			if err != nil {
				t.Fatal(err)
			}
			if ct := p2.Header.Get("Content-Type"); ct != "message/rfc822" {
				t.Errorf("part type %q", ct)
			}
			if got := p2.Header.Get("Content-Transfer-Encoding"); got != cte {
				t.Errorf("part CTE %q, want %q", got, cte)
			}
			orig, _ := io.ReadAll(p2)
			if string(orig) != original {
				t.Errorf("original not reproduced: %q", orig)
			}
		})
	}
}

func TestBuildReportInjection(t *testing.T) {
	info := Info{CTE: cte7bit, Subject: sanitizeValue("x\r\nBcc: evil@x.example"), MessageID: sanitizeValue("<a>\r\nX-Evil: 1")}
	in := ReportInput{
		Domain: "a.example", JournalAddress: "journal@a.example",
		EnvelopeSender: "a@x.example\r\nBcc: evil@x.example",
		Recipients:     []string{"b@x.example\r\nX-Injected: yes", "c@x.example\x00"},
		Groups:         []string{"g@x.example\nX-G: 1"},
		Direction:      "outbound\r\nX-D: 1",
		Original:       info, Boundary: "B",
	}
	b, full := buildAround(t, in, "x\r\n")
	msg, err := mail.ReadMessage(strings.NewReader(full))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"Bcc", "X-Evil", "X-Injected", "X-G", "X-D"} {
		if msg.Header.Get(h) != "" {
			t.Errorf("header %s injected", h)
		}
	}
	// No line of the text part starts with an injected header either.
	for _, line := range strings.Split(string(b.Prefix), "\r\n") {
		for _, bad := range []string{"Bcc:", "X-Evil:", "X-Injected:", "X-G:", "X-D:"} {
			if strings.HasPrefix(line, bad) {
				t.Errorf("injected line %q", line)
			}
		}
	}
	if strings.ContainsRune(string(b.Prefix), 0) {
		t.Error("NUL in report")
	}
}

func TestBuildReportNonASCIISubjectIsEncoded(t *testing.T) {
	info := Info{CTE: cte7bit, Subject: "Gr\u00fc\u00dfe"}
	b, err := BuildReport(ReportInput{Domain: "a.example", JournalAddress: "j@a.example", Original: info, Boundary: "B"})
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := bytes.Cut(b.Prefix, []byte("\r\n\r\n"))
	if !bytes.Contains(head, []byte("Subject: =?utf-8?")) {
		t.Fatalf("subject not RFC 2047 encoded:\n%s", head)
	}
	dec := new(mime.WordDecoder)
	msg, _ := mail.ReadMessage(bytes.NewReader(append(b.Prefix, b.Suffix...)))
	got, err := dec.DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || got != "Journal report: Gr\u00fc\u00dfe" {
		t.Fatalf("decoded %q %v", got, err)
	}
}

func TestBuildReportRequiresFields(t *testing.T) {
	if _, err := BuildReport(ReportInput{}); err == nil {
		t.Fatal("empty input accepted")
	}
}

func TestWrapBase64(t *testing.T) {
	src := bytes.Repeat([]byte{0, 1, 2, 0xff, '\r'}, 100)
	out, err := io.ReadAll(WrapBase64(bytes.NewReader(src)))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\r\n"), "\r\n") {
		if len(line) > 76 {
			t.Fatalf("line of %d characters", len(line))
		}
	}
	if !strings.HasSuffix(string(out), "\r\n") {
		t.Fatal("no final CRLF")
	}
}

// An address may be up to 254 bytes and a Message-ID far longer than a
// subject: neither may be cut at the subject bound, while the subject still is.
func TestBuildReportKeepsLongAddressesAndMessageIDs(t *testing.T) {
	long := strings.Repeat("a", 64) + "@" + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61) + ".example"
	long = long[:254]
	if len(long) != 254 {
		t.Fatalf("address is %d bytes", len(long))
	}
	longID := "<" + strings.Repeat("m", 600) + "@x.example>"
	original := "Message-ID: " + longID + "\r\nSubject: " + strings.Repeat("s", 300) + "\r\n\r\nbody\r\n"
	info, err := Inspect(strings.NewReader(original), "BOUNDARY123")
	if err != nil {
		t.Fatal(err)
	}
	if info.MessageID != longID {
		t.Errorf("scanned Message-ID is %d bytes, want %d", len(info.MessageID), len(longID))
	}
	// Only the report's own text is checked: the original is not in Prefix.
	b, _ := buildAround(t, ReportInput{
		Domain: "a.example", JournalAddress: "journal@a.example", EnvelopeSender: long,
		Recipients: []string{long}, Groups: []string{long},
		Direction: DirectionInbound, Original: info, Boundary: "BOUNDARY123",
	}, original)
	full := string(b.Prefix)
	for _, want := range []string{"Sender: " + long + "\r\n", "Recipients:\r\n  " + long + "\r\n", "Groups:\r\n  " + long + "\r\n", "Message-ID: " + longID + "\r\n"} {
		if !strings.Contains(full, want) {
			t.Errorf("report lacks %.40q... intact", want)
		}
	}
	if !strings.Contains(full, "Subject: Journal report: "+strings.Repeat("s", maxSubjectLen)+"\r\n") {
		t.Error("subject is not bounded at the subject length")
	}
	// Control characters are still stripped from the longer values.
	b, _ = buildAround(t, ReportInput{
		Domain: "a.example", JournalAddress: "journal@a.example", EnvelopeSender: long + "\r\nBcc: evil@x.example",
		Recipients: []string{"r@a.example\r\nX-Evil: 1"}, Direction: DirectionInbound,
		Original: Info{CTE: cte7bit, MessageID: "<a>\r\nX-Evil: 2"}, Boundary: "BOUNDARY123",
	}, original)
	full = string(b.Prefix)
	for _, bad := range []string{"\r\nBcc:", "\r\nX-Evil:"} {
		if strings.Contains(full, bad) {
			t.Errorf("report carries %q", bad)
		}
	}
}
