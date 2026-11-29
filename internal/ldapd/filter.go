package ldapd

import "strings"

// Filter caps. A mail client's autocomplete filter is a handful of nodes; a
// larger one is refused rather than evaluated against every entry.
const (
	maxFilterDepth    = 10
	maxFilterNodes    = 64
	maxSubstringBytes = 256
	maxSubstringAny   = 8
	maxFilterAttrLen  = 64
)

type filterKind uint8

const (
	fAnd filterKind = iota
	fOr
	fNot
	fEqual
	fSubstrings
	fPresent
	// fUndefined is a filter the directory cannot judge: ordering matches,
	// extensible matches. It evaluates to Undefined, never to an error, so a
	// client that puts an odd clause inside an OR still gets the other
	// branches.
	fUndefined
)

// Filter is a parsed search filter.
type Filter struct {
	kind     filterKind
	slot     int    // attribute slot (aCN and so on); slotUnknown for an attribute the directory lacks
	value    string // lower-cased assertion value
	initial  string
	final    string
	any      []string
	hasInit  bool
	hasFinal bool
	children []*Filter
}

// Context tags of the Filter CHOICE.
const (
	tagFilterAnd        = 0xa0
	tagFilterOr         = 0xa1
	tagFilterNot        = 0xa2
	tagFilterEquality   = 0xa3
	tagFilterSubstrings = 0xa4
	tagFilterGE         = 0xa5
	tagFilterLE         = 0xa6
	tagFilterPresent    = 0x87
	tagFilterApprox     = 0xa8
	tagFilterExtensible = 0xa9
)

// parseFilter reads one filter from the front of b and returns what follows.
func parseFilter(b []byte) (*Filter, []byte, error) {
	nodes := 0
	return parseFilterAt(b, 1, &nodes)
}

func parseFilterAt(b []byte, depth int, nodes *int) (*Filter, []byte, error) {
	tag, val, rest, err := tlv(b)
	if err != nil {
		return nil, nil, ErrMalformed
	}
	*nodes++
	if *nodes > maxFilterNodes || depth > maxFilterDepth {
		return nil, nil, ErrTooComplex
	}
	switch tag {
	case tagFilterAnd, tagFilterOr:
		f := &Filter{kind: fAnd}
		if tag == tagFilterOr {
			f.kind = fOr
		}
		for len(val) > 0 {
			var c *Filter
			c, val, err = parseFilterAt(val, depth+1, nodes)
			if err != nil {
				return nil, nil, err
			}
			f.children = append(f.children, c)
		}
		return f, rest, nil
	case tagFilterNot:
		c, tail, err := parseFilterAt(val, depth+1, nodes)
		if err != nil {
			return nil, nil, err
		}
		if len(tail) != 0 {
			return nil, nil, ErrMalformed
		}
		return &Filter{kind: fNot, children: []*Filter{c}}, rest, nil
	case tagFilterEquality, tagFilterApprox:
		attr, value, err := parseAssertion(val)
		if err != nil {
			return nil, nil, err
		}
		return &Filter{kind: fEqual, slot: canonicalAttr(attr), value: strings.ToLower(value)}, rest, nil
	case tagFilterGE, tagFilterLE:
		if _, _, err := parseAssertion(val); err != nil {
			return nil, nil, err
		}
		return &Filter{kind: fUndefined}, rest, nil
	case tagFilterPresent:
		if len(val) == 0 || len(val) > maxFilterAttrLen {
			return nil, nil, ErrMalformed
		}
		return &Filter{kind: fPresent, slot: canonicalAttr(string(val))}, rest, nil
	case tagFilterSubstrings:
		f, err := parseSubstrings(val)
		if err != nil {
			return nil, nil, err
		}
		return f, rest, nil
	case tagFilterExtensible:
		// The structure was walked for bounds; the content is not read.
		return &Filter{kind: fUndefined}, rest, nil
	}
	return nil, nil, ErrMalformed
}

// parseAssertion reads an AttributeValueAssertion body: description, value.
func parseAssertion(b []byte) (attr, value string, err error) {
	t, a, b, err := tlv(b)
	if err != nil || t != tagOctetString || len(a) == 0 || len(a) > maxFilterAttrLen {
		return "", "", ErrMalformed
	}
	t, v, b, err := tlv(b)
	if err != nil || t != tagOctetString || len(b) != 0 {
		return "", "", ErrMalformed
	}
	if len(v) > maxSubstringBytes {
		return "", "", ErrTooComplex
	}
	return string(a), string(v), nil
}

func parseSubstrings(b []byte) (*Filter, error) {
	t, a, b, err := tlv(b)
	if err != nil || t != tagOctetString || len(a) == 0 || len(a) > maxFilterAttrLen {
		return nil, ErrMalformed
	}
	t, parts, b, err := tlv(b)
	if err != nil || t != tagSequence || len(b) != 0 || len(parts) == 0 {
		return nil, ErrMalformed
	}
	f := &Filter{kind: fSubstrings, slot: canonicalAttr(string(a))}
	seen := 0
	for len(parts) > 0 {
		var tag byte
		var v []byte
		tag, v, parts, err = tlv(parts)
		if err != nil {
			return nil, ErrMalformed
		}
		if len(v) == 0 {
			return nil, ErrMalformed
		}
		if len(v) > maxSubstringBytes {
			return nil, ErrTooComplex
		}
		s := strings.ToLower(string(v))
		switch tag {
		case 0x80: // initial: first and at most once
			if seen != 0 {
				return nil, ErrMalformed
			}
			f.initial, f.hasInit = s, true
		case 0x81: // any
			if f.hasFinal {
				return nil, ErrMalformed
			}
			if len(f.any) >= maxSubstringAny {
				return nil, ErrTooComplex
			}
			f.any = append(f.any, s)
		case 0x82: // final: last and at most once
			if f.hasFinal {
				return nil, ErrMalformed
			}
			f.final, f.hasFinal = s, true
		default:
			return nil, ErrMalformed
		}
		seen++
	}
	return f, nil
}

// Attribute slots, and the names the entry answers with.
const (
	aCN = iota
	aDisplayName
	aMail
	aGivenName
	aSN
	aObjectClass
	numAttrs

	slotUnknown = -1
)

var attrNames = [numAttrs]string{"cn", "displayName", "mail", "givenName", "sn", "objectClass"}

// attrAliases maps what clients send (short names, aliases and OIDs, lower
// case) to a slot.
var attrAliases = map[string]int{
	"cn": aCN, "commonname": aCN, "2.5.4.3": aCN,
	"displayname": aDisplayName, "2.16.840.1.113730.3.1.241": aDisplayName,
	"mail": aMail, "rfc822mailbox": aMail, "0.9.2342.19200300.100.1.3": aMail,
	"givenname": aGivenName, "gn": aGivenName, "2.5.4.42": aGivenName,
	"sn": aSN, "surname": aSN, "2.5.4.4": aSN,
	"objectclass": aObjectClass, "2.5.4.0": aObjectClass,
}

// canonicalAttr maps an attribute description to its slot, or slotUnknown.
// Options (";lang-en") are dropped.
func canonicalAttr(desc string) int {
	if i := strings.IndexByte(desc, ';'); i >= 0 {
		desc = desc[:i]
	}
	if s, ok := attrAliases[strings.ToLower(desc)]; ok {
		return s
	}
	return slotUnknown
}

// tri is RFC 4511 three-valued filter logic.
type tri int8

const (
	triFalse tri = iota
	triTrue
	triUndefined
)

// eval judges the filter against one entry.
func (f *Filter) eval(e *entry) tri {
	switch f.kind {
	case fAnd:
		out := triTrue
		for _, c := range f.children {
			switch c.eval(e) {
			case triFalse:
				return triFalse
			case triUndefined:
				out = triUndefined
			}
		}
		return out
	case fOr:
		out := triFalse
		for _, c := range f.children {
			switch c.eval(e) {
			case triTrue:
				return triTrue
			case triUndefined:
				out = triUndefined
			}
		}
		return out
	case fNot:
		switch f.children[0].eval(e) {
		case triTrue:
			return triFalse
		case triFalse:
			return triTrue
		}
		return triUndefined
	case fPresent:
		if f.slot == slotUnknown {
			return triUndefined
		}
		return boolTri(len(e.raw[f.slot]) > 0)
	case fEqual:
		if f.slot == slotUnknown {
			return triUndefined
		}
		for _, v := range e.lower[f.slot] {
			if v == f.value {
				return triTrue
			}
		}
		return triFalse
	case fSubstrings:
		if f.slot == slotUnknown {
			return triUndefined
		}
		for _, v := range e.lower[f.slot] {
			if f.matchSubstrings(v) {
				return triTrue
			}
		}
		return triFalse
	}
	return triUndefined
}

// nodes counts the filter's nodes, for the log (the search text is never
// logged).
func (f *Filter) nodes() int {
	n := 1
	for _, c := range f.children {
		n += c.nodes()
	}
	return n
}

func boolTri(b bool) tri {
	if b {
		return triTrue
	}
	return triFalse
}

// matchSubstrings reports whether v (already lower case) fits the pattern:
// initial at the start, the any parts in order, final at the end, and no
// overlap between them.
func (f *Filter) matchSubstrings(v string) bool {
	if f.hasInit {
		if !strings.HasPrefix(v, f.initial) {
			return false
		}
		v = v[len(f.initial):]
	}
	if f.hasFinal && len(v) < len(f.final) {
		return false
	}
	end := len(v)
	if f.hasFinal {
		end -= len(f.final)
		if v[end:] != f.final {
			return false
		}
	}
	v = v[:end]
	for _, a := range f.any {
		i := strings.Index(v, a)
		if i < 0 {
			return false
		}
		v = v[i+len(a):]
	}
	return true
}
