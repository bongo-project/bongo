// Package disclaimer adds a domain's disclaimer to a raw RFC 5322 message.
//
// Only the body chain changes: a top-level text part, the first child of a
// multipart/mixed, the root of a multipart/related and every text child of a
// multipart/alternative. Each changed leaf is decoded, extended and encoded
// again; every other byte of the message (attachments, preamble, epilogue,
// forwarded messages, header order and folding) is copied unchanged. A message
// with no usable text part gets a text/plain part. Signed, encrypted and PGP
// armoured mail is left alone, because any change would break it.
//
// The package is pure: no I/O, no clock and no randomness, so the same input
// always gives the same bytes. A changed message starts with an
// X-Bongo-Disclaimer field naming the domain, which stops a second pass.
package disclaimer

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"html"
	"io"
	"mime"
	"mime/quotedprintable"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message/charset"

	"github.com/bongo-project/bongo/internal/mimesafe"
)

// maxHeaderBlock bounds the header block of any one entity.
const maxHeaderBlock = 64 << 10

// MarkerHeader is the field that records an applied disclaimer.
const MarkerHeader = "X-Bongo-Disclaimer"

// Reasons a message was left unchanged. They are fixed strings and are used
// as metric labels.
const (
	ReasonSigned      = "signed"
	ReasonEncrypted   = "encrypted"
	ReasonInlinePGP   = "inline_pgp"
	ReasonUnparseable = "unparseable"
	ReasonMarked      = "marked"
	ReasonEmpty       = "empty"
)

// Text is the disclaimer in both forms. Plain is required; a missing HTML
// form is derived from it. A caller with only an HTML disclaimer derives
// Plain first.
type Text struct {
	Plain string
	HTML  string
}

// Result says whether the message was changed and, if not, why.
type Result struct {
	Applied bool
	Reason  string
}

type field struct {
	name, value string
	start, end  int
}

type entity struct {
	start, end int // the whole entity; end excludes the break before a delimiter
	hdrEnd     int // start of the blank line
	bodyStart  int
	fields     []field
	mt         string
	params     map[string]string
	ctErr      bool
	depth      int
	top        bool
}

func (e *entity) first(name string) (field, bool) {
	for _, f := range e.fields {
		if f.name == name {
			return f, true
		}
	}
	return field{}, false
}

func (e *entity) count(name string) int {
	n := 0
	for _, f := range e.fields {
		if f.name == name {
			n++
		}
	}
	return n
}

type edit struct {
	start, end int
	repl       []byte
}

type applier struct {
	raw   []byte
	eol   string
	d     Text
	edits []edit
	parts int
	skip  string
}

// Apply returns raw with the disclaimer added, or raw itself and the reason
// when the message must not change. domain names the sending domain and is
// written to the marker field.
func Apply(raw []byte, d Text, domain string) ([]byte, Result) {
	if d.Plain == "" {
		return raw, Result{Reason: ReasonEmpty}
	}
	if d.HTML == "" {
		d.HTML = PlainToHTML(d.Plain)
	}
	if len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t') {
		return raw, Result{Reason: ReasonUnparseable}
	}
	a := &applier{raw: raw, eol: "\n", d: d}
	if i := bytes.IndexByte(raw, '\n'); i > 0 && raw[i-1] == '\r' {
		a.eol = "\r\n"
	}
	top := a.parse(0, len(raw), 0)
	top.top = true
	for _, f := range top.fields {
		if f.name == strings.ToLower(MarkerHeader) && strings.EqualFold(f.value, domain) {
			return raw, Result{Reason: ReasonMarked}
		}
	}
	if r := untouchable(top); r != "" {
		return raw, Result{Reason: r}
	}
	leaves, ok := a.chain(top)
	if a.skip != "" {
		return raw, Result{Reason: a.skip}
	}
	if !ok {
		return raw, Result{Reason: ReasonUnparseable}
	}
	changed := 0
	for _, l := range leaves {
		prep, pgp := a.prepare(l)
		if pgp {
			return raw, Result{Reason: ReasonInlinePGP}
		}
		if prep != nil && a.rewriteLeaf(l, prep) {
			changed++
		}
	}
	if changed == 0 {
		if !a.fallback(top) {
			return raw, Result{Reason: ReasonUnparseable}
		}
	}
	out := a.build(domain)
	return out, Result{Applied: true}
}

func (a *applier) build(domain string) []byte {
	sort.SliceStable(a.edits, func(i, j int) bool { return a.edits[i].start < a.edits[j].start })
	var b bytes.Buffer
	b.WriteString(MarkerHeader + ": " + sanitizeValue(domain) + a.eol)
	pos := 0
	for _, e := range a.edits {
		b.Write(a.raw[pos:e.start])
		b.Write(e.repl)
		pos = e.end
	}
	b.Write(a.raw[pos:])
	return b.Bytes()
}

func sanitizeValue(v string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
}

// untouchable names why a whole entity must not change, or "".
func untouchable(e *entity) string {
	switch e.mt {
	case "multipart/signed":
		return ReasonSigned
	case "multipart/encrypted":
		return ReasonEncrypted
	case "application/pkcs7-mime", "application/x-pkcs7-mime":
		if strings.EqualFold(e.params["smime-type"], "enveloped-data") {
			return ReasonEncrypted
		}
		return ReasonSigned
	}
	return ""
}

// parse reads the header block of the entity in [start,end).
func (a *applier) parse(start, end, depth int) *entity {
	e := &entity{start: start, end: end, depth: depth, mt: "text/plain", params: map[string]string{}}
	var sep bool
	e.hdrEnd, e.bodyStart, sep = splitHeaders(a.raw, start, end)
	if e.hdrEnd-start > maxHeaderBlock {
		a.skip = ReasonUnparseable
		e.ctErr = true
		e.hdrEnd, e.bodyStart = start, start
		return e
	}
	e.fields = parseFields(a.raw, start, e.hdrEnd)
	if !sep {
		// No blank line ends the header block, so there is no body and no
		// place to add a field: a rewrite would put both at one offset.
		e.ctErr = true
		return e
	}
	if e.count("content-type") > 1 || e.count("content-transfer-encoding") > 1 {
		e.ctErr = true
		return e
	}
	if f, ok := e.first("content-type"); ok {
		mt, params, err := mime.ParseMediaType(f.value)
		if err != nil {
			e.ctErr = true
			e.mt = ""
			return e
		}
		e.mt, e.params = mt, params
	}
	return e
}

// splitHeaders finds the blank line that ends the header block. sep is false
// when there is none.
func splitHeaders(raw []byte, start, end int) (hdrEnd, bodyStart int, sep bool) {
	for pos := start; pos < end; {
		nl := bytes.IndexByte(raw[pos:end], '\n')
		next, line := end, raw[pos:end]
		if nl >= 0 {
			next, line = pos+nl+1, raw[pos:pos+nl]
		}
		if len(bytes.TrimSuffix(line, []byte("\r"))) == 0 {
			return pos, next, true
		}
		pos = next
	}
	return end, end, false
}

func parseFields(raw []byte, start, end int) []field {
	var out []field
	var sb strings.Builder
	cur := -1
	flush := func() {
		if cur >= 0 {
			out[cur].value = strings.TrimSpace(sb.String())
		}
		sb.Reset()
		cur = -1
	}
	for pos := start; pos < end; {
		nl := bytes.IndexByte(raw[pos:end], '\n')
		next, line := end, raw[pos:end]
		if nl >= 0 {
			next, line = pos+nl+1, raw[pos:pos+nl]
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		switch {
		case len(line) > 0 && (line[0] == ' ' || line[0] == '\t') && cur >= 0:
			out[cur].end = next
			sb.WriteByte(' ')
			sb.Write(bytes.TrimSpace(line))
		default:
			flush()
			if i := bytes.IndexByte(line, ':'); i > 0 {
				name := strings.ToLower(strings.TrimSpace(string(line[:i])))
				if name != "" {
					out = append(out, field{name: name, start: pos, end: next})
					cur = len(out) - 1
					sb.Write(bytes.TrimSpace(line[i+1:]))
				}
			}
		}
		pos = next
	}
	flush()
	return out
}

// children splits a multipart entity into its parts. It reports false when
// the structure cannot be read: no boundary, no closing delimiter or too many
// parts.
func (a *applier) children(e *entity) (kids []*entity, closeAt int, ok bool) {
	b := e.params["boundary"]
	if b == "" || e.depth >= mimesafe.MaxDepth {
		return nil, 0, false
	}
	type delim struct {
		line, next int
		closing    bool
	}
	var ds []delim
	prefix := []byte("--" + b)
	for pos := e.bodyStart; pos < e.end; {
		nl := bytes.IndexByte(a.raw[pos:e.end], '\n')
		next, line := e.end, a.raw[pos:e.end]
		if nl >= 0 {
			next, line = pos+nl+1, a.raw[pos:pos+nl]
		}
		if bytes.HasPrefix(line, prefix) {
			rest := bytes.Trim(line[len(prefix):], " \t\r")
			switch {
			case len(rest) == 0:
				ds = append(ds, delim{pos, next, false})
			case bytes.Equal(rest, []byte("--")):
				ds = append(ds, delim{pos, next, true})
			}
			if len(ds) > mimesafe.MaxParts {
				return nil, 0, false
			}
		}
		pos = next
	}
	if len(ds) == 0 || !ds[len(ds)-1].closing {
		return nil, 0, false
	}
	for k, d := range ds {
		if d.closing {
			// Delimiters after the first closing one belong to the epilogue.
			return kids, d.line, true
		}
		pe := e.end
		if k+1 < len(ds) {
			pe = ds[k+1].line
			if pe-2 >= d.next && a.raw[pe-2] == '\r' && a.raw[pe-1] == '\n' {
				pe -= 2
			} else if pe-1 >= d.next && a.raw[pe-1] == '\n' {
				pe--
			}
		}
		if d.next > pe {
			continue
		}
		if a.parts++; a.parts > mimesafe.MaxParts {
			return nil, 0, false
		}
		kids = append(kids, a.parse(d.next, pe, e.depth+1))
	}
	return nil, 0, false
}

// attachment reports whether a text part is a file rather than the body: an
// attachment disposition, a file name, or, with no inline disposition, a name
// parameter on Content-Type, as older clients mark files.
func attachment(e *entity) bool {
	if f, ok := e.first("content-disposition"); ok {
		dt, params, err := mime.ParseMediaType(f.value)
		if err != nil || dt == "attachment" || params["filename"] != "" {
			return true
		}
		if dt == "inline" {
			return false
		}
	}
	return e.params["name"] != ""
}

// chain collects the text leaves of the body chain. It reports false when the
// chain's structure cannot be read; a signed or encrypted entity inside the
// chain sets a.skip.
func (a *applier) chain(e *entity) ([]*entity, bool) {
	if e.ctErr {
		return nil, false
	}
	if r := untouchable(e); r != "" {
		a.skip = r
		return nil, true
	}
	switch {
	case e.mt == "text/plain" || e.mt == "text/html":
		if attachment(e) {
			return nil, true
		}
		return []*entity{e}, true
	case strings.HasPrefix(e.mt, "multipart/"):
		kids, _, ok := a.children(e)
		if !ok {
			return nil, false
		}
		if len(kids) == 0 {
			return nil, true
		}
		var picks []*entity
		switch e.mt {
		case "multipart/alternative":
			picks = kids
		case "multipart/related":
			picks = kids[:1]
			if s := strings.Trim(strings.TrimSpace(e.params["start"]), "<>"); s != "" {
				for _, k := range kids {
					if f, ok := k.first("content-id"); ok && strings.Trim(f.value, "<> ") == s {
						picks = []*entity{k}
						break
					}
				}
			}
		case "multipart/mixed", "multipart/parallel", "multipart/report":
			picks = kids[:1]
		default:
			return nil, true
		}
		var out []*entity
		for _, k := range picks {
			l, ok := a.chain(k)
			if !ok {
				return nil, false
			}
			out = append(out, l...)
		}
		return out, true
	}
	return nil, true
}

type prepared struct {
	text string // decoded, UTF-8, LF line ends
	b64  bool
}

// prepare decodes a leaf. A nil result means the leaf cannot be changed. The
// second result is true when the text carries PGP armour.
func (a *applier) prepare(l *entity) (*prepared, bool) {
	body := a.raw[l.bodyStart:l.end]
	if bytes.Contains(body, []byte("-----BEGIN PGP")) && l.mt == "text/plain" {
		return nil, true
	}
	cte := "7bit"
	if f, ok := l.first("content-transfer-encoding"); ok {
		cte = strings.ToLower(f.value)
	}
	var dec []byte
	p := &prepared{}
	switch cte {
	case "7bit", "8bit", "binary":
		dec = body
	case "quoted-printable":
		b, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body)))
		if err != nil {
			return nil, false
		}
		dec = b
	case "base64":
		clean := bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, body)
		b, err := base64.StdEncoding.DecodeString(string(clean))
		if err != nil {
			b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(string(clean), "="))
			if err != nil {
				return nil, false
			}
		}
		dec = b
		p.b64 = true
	default:
		return nil, false
	}
	switch cs := strings.ToLower(l.params["charset"]); cs {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		if !utf8.Valid(dec) {
			return nil, false
		}
	default:
		r, err := charset.Reader(cs, bytes.NewReader(dec))
		if err != nil {
			return nil, false
		}
		dec, err = io.ReadAll(r)
		if err != nil || !utf8.Valid(dec) {
			return nil, false
		}
	}
	if bytes.Contains(dec, []byte("-----BEGIN PGP")) && l.mt == "text/plain" {
		return nil, true
	}
	p.text = strings.ReplaceAll(string(dec), "\r\n", "\n")
	return p, false
}

// rewriteLeaf records the edits for one text leaf and reports whether it
// could do so.
func (a *applier) rewriteLeaf(l *entity, p *prepared) bool {
	var text string
	if l.mt == "text/html" {
		if a.d.HTML == "" {
			return false
		}
		block := `<div class="bongo-disclaimer">` + a.d.HTML + `</div>`
		src := fixMetaCharset(p.text)
		if i := lastFoldIndex(src, "</body>"); i >= 0 {
			text = src[:i] + block + src[i:]
		} else {
			text = src + block + "\n"
		}
	} else {
		if a.d.Plain == "" {
			return false
		}
		text = strings.TrimRight(p.text, "\n") + "\n\n" + a.d.Plain + "\n"
	}
	cte, body := "quoted-printable", encodeQP(text, a.eol)
	if p.b64 {
		cte, body = "base64", encodeBase64([]byte(strings.ReplaceAll(text, "\n", a.eol)), a.eol)
	}
	if !l.top {
		body = strings.TrimSuffix(body, a.eol)
	}
	a.edits = append(a.edits, edit{l.bodyStart, l.end, []byte(body)})
	a.setField(l, "content-type", "Content-Type: "+a.contentType(l)+a.eol)
	a.setField(l, "content-transfer-encoding", "Content-Transfer-Encoding: "+cte+a.eol)
	return true
}

func (a *applier) contentType(l *entity) string {
	params := map[string]string{}
	for k, v := range l.params {
		params[k] = v
	}
	params["charset"] = "utf-8"
	if l.mt == "text/plain" {
		delete(params, "format")
		delete(params, "delsp")
	}
	return mime.FormatMediaType(l.mt, params)
}

// setField replaces a header field of l, or adds it at the end of the block.
func (a *applier) setField(l *entity, name, line string) {
	if f, ok := l.first(name); ok {
		a.edits = append(a.edits, edit{f.start, f.end, []byte(line)})
		return
	}
	a.edits = append(a.edits, edit{l.hdrEnd, l.hdrEnd, []byte(line)})
}

// metaScanLimit bounds how far into an HTML part fixMetaCharset looks.
const metaScanLimit = 64 << 10

// fixMetaCharset rewrites every charset named by a <meta> tag before <body>
// to utf-8, since the part is re-encoded as UTF-8 and a client that honours
// the tag would otherwise decode it with the old charset. It looks at most
// metaScanLimit bytes and each step moves forward, so the scan is linear.
func fixMetaCharset(s string) string {
	head := s[:min(len(s), metaScanLimit)]
	low := asciiLower(head)
	if i := strings.Index(low, "<body"); i >= 0 {
		head, low = head[:i], low[:i]
	}
	var b strings.Builder
	last := 0
	for pos := 0; pos < len(low); {
		i := strings.Index(low[pos:], "<meta")
		if i < 0 {
			break
		}
		i += pos + len("<meta")
		if i < len(low) && !isTagSpace(low[i]) && low[i] != '/' && low[i] != '>' {
			pos = i
			continue
		}
		j := strings.IndexByte(low[i:], '>')
		if j < 0 {
			break
		}
		j += i
		for k := i; k < j; {
			c := strings.Index(low[k:j], "charset")
			if c < 0 {
				break
			}
			v := k + c + len("charset")
			for v < j && isTagSpace(low[v]) {
				v++
			}
			if v >= j || low[v] != '=' {
				k = v
				continue
			}
			v++
			for v < j && isTagSpace(low[v]) {
				v++
			}
			ve := v
			if v < j && (low[v] == '"' || low[v] == '\'') {
				v++
				ve = v
				for ve < j && low[ve] != low[v-1] {
					ve++
				}
			} else {
				for ve < j && !isTagSpace(low[ve]) && !strings.ContainsRune("\"';/", rune(low[ve])) {
					ve++
				}
			}
			if ve > v {
				b.WriteString(head[last:v])
				b.WriteString("utf-8")
				last = ve
			}
			k = ve
		}
		pos = j + 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func isTagSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

// asciiLower lower-cases ASCII letters only, so byte offsets are kept.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// lastFoldIndex finds the last ASCII case-insensitive occurrence of sub.
func lastFoldIndex(s, sub string) int {
	for i := len(s) - len(sub); i >= 0; i-- {
		if strings.EqualFold(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

func encodeQP(text, eol string) string {
	var b bytes.Buffer
	w := quotedprintable.NewWriter(&b)
	_, _ = w.Write([]byte(text))
	_ = w.Close()
	out := b.String()
	if eol != "\r\n" {
		out = strings.ReplaceAll(out, "\r\n", eol)
	}
	return out
}

func encodeBase64(data []byte, eol string) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for len(enc) > 76 {
		b.WriteString(enc[:76] + eol)
		enc = enc[76:]
	}
	b.WriteString(enc + eol)
	return b.String()
}

// fallback adds a text/plain part when no leaf could be changed.
func (a *applier) fallback(top *entity) bool {
	plain := a.d.Plain
	a.edits, a.parts = nil, 0
	partHeaders := "Content-Type: text/plain; charset=utf-8" + a.eol + "Content-Transfer-Encoding: quoted-printable" + a.eol + a.eol
	body := encodeQP(plain+"\n", a.eol)
	if top.mt == "multipart/mixed" {
		_, closeAt, ok := a.children(top)
		if !ok {
			return false
		}
		a.edits = append(a.edits, edit{closeAt, closeAt, []byte("--" + top.params["boundary"] + a.eol + partHeaders + body)})
		return true
	}
	// Wrap the whole entity in a new multipart/mixed.
	boundary := a.newBoundary()
	moved := map[string]bool{"content-type": true, "content-transfer-encoding": true, "content-disposition": true, "content-id": true, "content-description": true}
	var inner bytes.Buffer
	for _, f := range top.fields {
		if moved[f.name] {
			inner.Write(a.raw[f.start:f.end])
			a.edits = append(a.edits, edit{f.start, f.end, nil})
		}
	}
	add := "Content-Type: multipart/mixed; boundary=\"" + boundary + "\"" + a.eol
	if _, ok := top.first("mime-version"); !ok {
		add = "MIME-Version: 1.0" + a.eol + add
	}
	a.edits = append(a.edits, edit{top.hdrEnd, top.hdrEnd, []byte(add)})
	pre := "--" + boundary + a.eol + inner.String() + a.eol
	a.edits = append(a.edits, edit{top.bodyStart, top.bodyStart, []byte(pre)})
	post := a.eol + "--" + boundary + a.eol + partHeaders + body + "--" + boundary + "--" + a.eol
	a.edits = append(a.edits, edit{top.end, top.end, []byte(post)})
	return true
}

// newBoundary derives a boundary from the message that does not occur in it.
func (a *applier) newBoundary() string {
	sum := sha256.Sum256(a.raw)
	h := hex.EncodeToString(sum[:])
	for n := 0; ; n++ {
		b := "=_bongo_" + h[:24]
		if n > 0 {
			b += "_" + strconv.Itoa(n)
		}
		if !bytes.Contains(a.raw, []byte(b)) {
			return b
		}
	}
}

// PlainToHTML renders a plain-text disclaimer as HTML.
func PlainToHTML(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>\n")
}
