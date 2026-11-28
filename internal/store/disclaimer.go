package store

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/disclaimer"
	"github.com/bongo-project/bongo/internal/web/sanitize"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Limits on one domain's disclaimer.
const (
	MaxDisclaimerBytes = 8 << 10
	MaxDisclaimerLines = 50
)

// DisclaimerKey returns the Pebble key of a domain's disclaimer:
// /system/domain/{domain}/disclaimer, a DomainDisclaimer protobuf. The key
// lies under /system/domain/{d}/, so PurgeDomainConfig removes it.
func DisclaimerKey(domain string) []byte {
	return []byte("/system/domain/" + strings.ToLower(strings.TrimSpace(domain)) + "/disclaimer")
}

// DisclaimerFieldError names the form field a disclaimer value was refused for.
type DisclaimerFieldError struct {
	Field string // "text", "html" or "empty"
	Msg   string
}

func (e *DisclaimerFieldError) Error() string {
	return "disclaimer: " + e.Field + ": " + e.Msg
}

var disclaimerBlankRun = regexp.MustCompile(`\n{3,}`)

// NormalizeDisclaimer validates d and rewrites it into the stored form: the
// plain text with LF line ends and trimmed, the HTML sanitised with the
// compose policy. It changes d only on success.
func NormalizeDisclaimer(d *bongov1.DomainDisclaimer) error {
	if d == nil {
		return &DisclaimerFieldError{Field: "empty", Msg: "missing disclaimer"}
	}
	text := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(d.Text, "\r\n", "\n"), "\r", "\n"))
	if !utf8.ValidString(text) {
		return &DisclaimerFieldError{Field: "text", Msg: "not valid UTF-8"}
	}
	for _, r := range text {
		if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f) {
			return &DisclaimerFieldError{Field: "text", Msg: "control characters are not allowed"}
		}
	}
	text = disclaimerBlankRun.ReplaceAllString(text, "\n\n")
	if len(text) > MaxDisclaimerBytes {
		return &DisclaimerFieldError{Field: "text", Msg: fmt.Sprintf("at most %d bytes", MaxDisclaimerBytes)}
	}
	if text != "" && strings.Count(text, "\n")+1 > MaxDisclaimerLines {
		return &DisclaimerFieldError{Field: "text", Msg: fmt.Sprintf("at most %d lines", MaxDisclaimerLines)}
	}
	var clean string
	if strings.TrimSpace(d.Html) != "" {
		if !utf8.ValidString(d.Html) {
			return &DisclaimerFieldError{Field: "html", Msg: "not valid UTF-8"}
		}
		clean = strings.TrimSpace(sanitize.Compose(balanceHTML(sanitize.Compose(d.Html))))
		if len(clean) > MaxDisclaimerBytes {
			return &DisclaimerFieldError{Field: "html", Msg: fmt.Sprintf("at most %d bytes", MaxDisclaimerBytes)}
		}
	}
	if d.Enabled && text == "" && clean == "" {
		return &DisclaimerFieldError{Field: "empty", Msg: "an enabled disclaimer needs text"}
	}
	d.Text, d.Html = text, clean
	return nil
}

// DisclaimerText returns the disclaimer in the form disclaimer.Apply takes: a
// missing plain form is derived from the HTML, and Apply derives a missing
// HTML form from the plain text.
func DisclaimerText(d *bongov1.DomainDisclaimer) disclaimer.Text {
	t := disclaimer.Text{Plain: d.GetText(), HTML: d.GetHtml()}
	if t.Plain == "" && t.HTML != "" {
		t.Plain = disclaimerPlain(t.HTML)
	}
	return t
}

// balanceHTML parses s as the content of a <div> and renders it again, so
// every element is closed and a stray end tag such as </div> or </body> is
// dropped: the disclaimer is inserted inside our own wrapper before the
// message's </body>, and must not close either. The caller sanitises the
// result again.
func balanceHTML(s string) string {
	ctx := &html.Node{Type: html.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := html.ParseFragment(strings.NewReader(s), ctx)
	if err != nil {
		return html.EscapeString(s)
	}
	var b strings.Builder
	for _, n := range nodes {
		if err := html.Render(&b, n); err != nil {
			return html.EscapeString(s)
		}
	}
	return b.String()
}

// disclaimerBlocks are the elements that end a line in the plain form; the
// paragraph-like ones in disclaimerParas leave a blank line.
var (
	disclaimerBlocks = map[string]bool{"br": true, "div": true, "li": true, "tr": true, "ul": true, "ol": true, "table": true, "hr": true}
	disclaimerParas  = map[string]bool{"p": true, "blockquote": true, "pre": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true}
)

// disclaimerPlain derives the plain form of an HTML disclaimer: line breaks
// and block elements become newlines, paragraphs a blank line, and runs of
// white space within a line collapses to one space.
func disclaimerPlain(src string) string {
	var b strings.Builder
	z := html.NewTokenizer(strings.NewReader(src))
	skip := 0
loop:
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			break loop
		case html.TextToken:
			if skip == 0 {
				// A line end in the source is only white space in HTML.
				b.WriteString(strings.Map(func(r rune) rune {
					if r == '\n' || r == '\r' {
						return ' '
					}
					return r
				}, string(z.Text())))
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch n := string(name); {
			case n == "script" || n == "style" || n == "head" || n == "title" || n == "template":
				if tt == html.StartTagToken {
					skip++
				} else if skip > 0 {
					skip--
				}
			case disclaimerParas[n]:
				b.WriteString("\n\n")
			case disclaimerBlocks[n]:
				b.WriteByte('\n')
			}
		}
	}
	lines := strings.Split(b.String(), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	out := strings.TrimSpace(strings.Join(lines, "\n"))
	return disclaimerBlankRun.ReplaceAllString(out, "\n\n")
}

// DisclaimerStore reads and writes per-domain disclaimers. Writes are one
// plain PUT through Raft.
type DisclaimerStore struct {
	pebble  *PebbleStore
	applier RaftApplier
}

// NewDisclaimerStore creates a DisclaimerStore.
func NewDisclaimerStore(pebble *PebbleStore, applier RaftApplier) *DisclaimerStore {
	return &DisclaimerStore{pebble: pebble, applier: applier}
}

// Get returns the domain's disclaimer, or (nil, nil) when none is set.
func (s *DisclaimerStore) Get(domain string) (*bongov1.DomainDisclaimer, error) {
	data, err := s.pebble.Get(DisclaimerKey(domain))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("disclaimer get %q: %w", domain, err)
	}
	var d bongov1.DomainDisclaimer
	if err := proto.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("disclaimer get %q: unmarshal: %w", domain, err)
	}
	return &d, nil
}

// Put validates, normalises and stores the disclaimer, stamping updated_at and
// updated_by. A validation failure writes nothing and returns a
// *DisclaimerFieldError.
func (s *DisclaimerStore) Put(domain string, d *bongov1.DomainDisclaimer, updatedBy string) error {
	c := proto.Clone(d).(*bongov1.DomainDisclaimer)
	if err := NormalizeDisclaimer(c); err != nil {
		return err
	}
	c.UpdatedAt = time.Now().Unix()
	c.UpdatedBy = updatedBy
	data, err := proto.Marshal(c)
	if err != nil {
		return fmt.Errorf("disclaimer put %q: marshal: %w", domain, err)
	}
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: DisclaimerKey(domain), Value: data}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("disclaimer put %q: raft: %w", domain, err)
	}
	return nil
}
