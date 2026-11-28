package journal

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits of the original-message scan.
const (
	// maxHeaderScan bounds how much of the original is read to find its
	// Subject and Message-ID.
	maxHeaderScan = 256 << 10
	// maxSubjectLen bounds the original subject copied into the report.
	maxSubjectLen = 200
	// maxAddressLen bounds an address in the report: a 64-byte local part,
	// "@" and a 255-byte domain (RFC 5321), so no legal address is cut.
	maxAddressLen = 320
	// maxMessageIDLen bounds the original Message-ID: the longest header
	// line (998 bytes) less "Message-ID: ".
	maxMessageIDLen = 998 - len("Message-ID: ")
	// maxLine is the longest line (without CRLF) 7bit and 8bit allow (RFC 5321).
	maxLine = 998
)

// Content-Transfer-Encodings of the embedded message/rfc822 part.
const (
	cte7bit   = "7bit"
	cte8bit   = "8bit"
	cteBinary = "binary"
)

// Info is what one streaming pass over the original learns.
type Info struct {
	Size int64
	// CTE is the transfer encoding the original needs as an embedded part:
	// 7bit, 8bit, or binary for a line over 998 bytes, a NUL or a bare CR.
	CTE string
	// BoundaryHit is true when the candidate boundary occurs in the original.
	BoundaryHit bool
	Subject     string
	MessageID   string
}

// Inspect reads r once, in a stream, and reports its size, the transfer
// encoding it needs, whether boundary occurs in it, and its Subject and
// Message-ID. Nothing but the header block is held in memory.
func Inspect(r io.Reader, boundary string) (Info, error) {
	var info Info
	info.CTE = cte7bit
	needle := []byte(boundary)
	var tail []byte
	var header bytes.Buffer
	headerDone := false
	line := 0
	pendingCR := false
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if len(needle) > 0 && !info.BoundaryHit {
				joined := append(tail, chunk...)
				if bytes.Contains(joined, needle) {
					info.BoundaryHit = true
				}
				keep := min(len(needle)-1, len(joined))
				tail = append(tail[:0], joined[len(joined)-keep:]...)
			}
			if !headerDone && header.Len() < maxHeaderScan {
				room := maxHeaderScan - header.Len()
				header.Write(chunk[:min(room, len(chunk))])
				if i := bytes.Index(header.Bytes(), []byte("\r\n\r\n")); i >= 0 {
					header.Truncate(i + 2)
					headerDone = true
				} else if i := bytes.Index(header.Bytes(), []byte("\n\n")); i >= 0 {
					header.Truncate(i + 1)
					headerDone = true
				}
			}
			for _, b := range chunk {
				if pendingCR && b != '\n' {
					info.CTE = cteBinary // CR not followed by LF
				}
				switch b {
				case 0:
					info.CTE = cteBinary
					line++
				case '\r':
					pendingCR = true
					continue
				case '\n':
					line = 0
				default:
					line++
					if b >= 0x80 && info.CTE == cte7bit {
						info.CTE = cte8bit
					}
				}
				pendingCR = false
				if line > maxLine {
					info.CTE = cteBinary
				}
			}
			info.Size += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Info{}, fmt.Errorf("scanning message: %w", err)
		}
	}
	if pendingCR {
		info.CTE = cteBinary
	}
	info.Subject, info.MessageID = headerFields(header.Bytes())
	return info, nil
}

// headerFields returns the unfolded Subject and Message-ID of a header block.
func headerFields(block []byte) (subject, messageID string) {
	block = bytes.ReplaceAll(block, []byte("\r\n"), []byte("\n"))
	tr := textproto.NewReader(bufio.NewReader(io.MultiReader(bytes.NewReader(block), strings.NewReader("\n"))))
	h, _ := tr.ReadMIMEHeader()
	return sanitizeValue(h.Get("Subject")), sanitizeMessageID(h.Get("Message-Id"))
}

// sanitizeValue sanitizes a free-text value such as a subject, bounded at
// maxSubjectLen.
func sanitizeValue(s string) string { return sanitizeBounded(s, maxSubjectLen) }

// sanitizeAddress sanitizes an address, bounded at maxAddressLen.
func sanitizeAddress(s string) string { return sanitizeBounded(s, maxAddressLen) }

// sanitizeMessageID sanitizes a Message-ID, bounded at maxMessageIDLen.
func sanitizeMessageID(s string) string { return sanitizeBounded(s, maxMessageIDLen) }

// sanitizeBounded turns every control character, CR and LF included, into a
// space, collapses runs of spaces and trims. It also drops invalid UTF-8 and
// keeps at most limit bytes, never splitting a character, so a value can never
// break out of its line or header.
func sanitizeBounded(s string, limit int) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range s {
		if r == utf8.RuneError || r < ' ' || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 {
			r = ' '
		}
		if r == ' ' {
			if lastSpace {
				continue
			}
			lastSpace = true
		} else {
			lastSpace = false
		}
		if b.Len()+utf8.RuneLen(r) > limit {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// NewBoundary returns a MIME boundary of 128 random bits.
func NewBoundary() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("journal boundary: %w", err)
	}
	return "bongo-journal-" + hex.EncodeToString(b[:]), nil
}

// ReportInput is what a report describes.
type ReportInput struct {
	Domain         string
	JournalAddress string
	// EnvelopeSender is the MAIL FROM, "" for the null sender.
	EnvelopeSender string
	Recipients     []string
	Groups         []string
	Direction      string
	Original       Info
	Boundary       string
	// Binary embeds the original as a base64 application/octet-stream
	// original.eml instead of message/rfc822. The caller sets it when the
	// original needs the binary encoding and the report has to travel by SMTP.
	Binary bool
	Now    time.Time
}

// Built is the report with the original cut out: Prefix, then the original
// (or its base64 form), then Suffix.
type Built struct {
	Prefix, Suffix []byte
	MessageID      string
	Subject        string
}

// BuildReport builds the report around the original. The original is not
// copied into the result; the caller places it between Prefix and Suffix.
// Every value is stripped of CR, LF and control characters.
func BuildReport(in ReportInput) (*Built, error) {
	if in.Boundary == "" || in.Domain == "" || in.JournalAddress == "" {
		return nil, errors.New("journal report: boundary, domain and address are required")
	}
	domain := sanitizeToken(in.Domain)
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("journal report: %w", err)
	}
	messageID := "<" + hex.EncodeToString(id[:]) + "@" + domain + ">"
	subject := "Journal report: " + sanitizeValue(in.Original.Subject)
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}

	var body strings.Builder
	body.WriteString("Sender: " + sanitizeAddress(in.EnvelopeSender) + "\r\n")
	body.WriteString("Recipients:\r\n")
	for _, r := range in.Recipients {
		body.WriteString("  " + sanitizeAddress(r) + "\r\n")
	}
	if len(in.Groups) > 0 {
		body.WriteString("Groups:\r\n")
		for _, g := range in.Groups {
			body.WriteString("  " + sanitizeAddress(g) + "\r\n")
		}
	}
	body.WriteString("Message-ID: " + sanitizeMessageID(in.Original.MessageID) + "\r\n")
	body.WriteString("Direction: " + sanitizeToken(in.Direction) + "\r\n")
	text := body.String()
	textCTE := cte7bit
	if !isASCII(text) {
		textCTE = cte8bit
	}

	var p strings.Builder
	p.WriteString("From: postmaster@" + domain + "\r\n")
	p.WriteString("To: " + sanitizeToken(in.JournalAddress) + "\r\n")
	p.WriteString("Subject: " + encodeHeader(subject) + "\r\n")
	p.WriteString("Date: " + now.UTC().Format(time.RFC1123Z) + "\r\n")
	p.WriteString("Message-ID: " + messageID + "\r\n")
	p.WriteString("MIME-Version: 1.0\r\n")
	p.WriteString("Auto-Submitted: auto-generated\r\n")
	p.WriteString("Content-Type: multipart/mixed; boundary=\"" + in.Boundary + "\"\r\n")
	p.WriteString("\r\n")
	p.WriteString("--" + in.Boundary + "\r\n")
	p.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	p.WriteString("Content-Transfer-Encoding: " + textCTE + "\r\n")
	p.WriteString("\r\n")
	p.WriteString(text)
	p.WriteString("\r\n--" + in.Boundary + "\r\n")
	if in.Binary {
		p.WriteString("Content-Type: application/octet-stream; name=\"original.eml\"\r\n")
		p.WriteString("Content-Transfer-Encoding: base64\r\n")
		p.WriteString("Content-Disposition: attachment; filename=\"original.eml\"\r\n")
	} else {
		p.WriteString("Content-Type: message/rfc822\r\n")
		p.WriteString("Content-Transfer-Encoding: " + in.Original.CTE + "\r\n")
		p.WriteString("Content-Disposition: attachment\r\n")
	}
	p.WriteString("\r\n")
	return &Built{
		Prefix:    []byte(p.String()),
		Suffix:    []byte("\r\n--" + in.Boundary + "--\r\n"),
		MessageID: messageID,
		Subject:   subject,
	}, nil
}

// sanitizeToken keeps what can sit in an address or token: no space, control
// character, angle bracket or quote.
func sanitizeToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r <= ' ' || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == '<' || r == '>' || r == '"' || r == utf8.RuneError {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// encodeHeader returns s as a header value, RFC 2047 encoded when it is not
// plain ASCII.
func encodeHeader(s string) string {
	if isASCII(s) {
		return s
	}
	return mime.QEncoding.Encode("utf-8", s)
}

// WrapBase64 returns a reader of r in base64 with 76-character CRLF lines. It
// streams, so a large original is never held in memory.
//
// Closing the returned reader before the end releases the encoder goroutine:
// its next write into the pipe fails and it returns.
func WrapBase64(r io.Reader) io.ReadCloser { return wrapBase64(r, nil) }

// wrapBase64 is WrapBase64 with exited, when not nil, called as the encoder
// goroutine returns.
func wrapBase64(r io.Reader, exited func()) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		if exited != nil {
			defer exited()
		}
		lw := &lineWrapper{w: pw}
		enc := base64.NewEncoder(base64.StdEncoding, lw)
		_, err := io.Copy(enc, r)
		if err == nil {
			err = enc.Close()
		}
		if err == nil {
			err = lw.finish()
		}
		_ = pw.CloseWithError(err)
	}()
	return pr
}

// lineWrapper inserts CRLF after every 76 bytes written through it.
type lineWrapper struct {
	w   io.Writer
	col int
}

func (l *lineWrapper) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(76-l.col, len(p))
		if _, err := l.w.Write(p[:n]); err != nil {
			return written, err
		}
		written += n
		l.col += n
		p = p[n:]
		if l.col == 76 {
			if _, err := l.w.Write([]byte("\r\n")); err != nil {
				return written, err
			}
			l.col = 0
		}
	}
	return written, nil
}

func (l *lineWrapper) finish() error {
	if l.col > 0 {
		l.col = 0
		_, err := l.w.Write([]byte("\r\n"))
		return err
	}
	return nil
}
