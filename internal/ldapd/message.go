package ldapd

import "math"

// LDAP result codes the server answers with (RFC 4511 section 4.1.9).
const (
	resSuccess                  = 0
	resOperationsError          = 1
	resProtocolError            = 2
	resSizeLimitExceeded        = 4
	resAuthMethodNotSupported   = 7
	resUnavailableCritExtension = 12
	resConfidentialityRequired  = 13
	resNoSuchObject             = 32
	resInappropriateAuth        = 48
	resInvalidCredentials       = 49
	resInsufficientAccessRights = 50
	resBusy                     = 51
	resUnavailable              = 52
	resUnwillingToPerform       = 53
	resOther                    = 80
)

// Object identifiers and context tags.
const (
	oidStartTLS              = "1.3.6.1.4.1.1466.20037"
	oidNoticeOfDisconnection = "1.3.6.1.4.1.1466.20036"

	tagExtResponseName = 0x8a
	tagExtRequestName  = 0x80
	tagSimpleAuth      = 0x80
	tagSASLAuth        = 0xa3
)

// Search scopes.
const (
	scopeBase = 0
	scopeOne  = 1
	scopeSub  = 2
)

// Field bounds, checked before a value is copied.
const (
	maxSearchAttrs       = 64
	maxAttrNameBytes     = 64
	maxBaseDNBytes       = 512
	maxBindNameBytes     = 512
	maxBindPasswordBytes = 1024
	maxControlOIDBytes   = 128
	maxExtendedNameBytes = 128
	maxSizeLimitValue    = math.MaxInt32
)

// Control is one request control. Only the criticality matters here.
type Control struct {
	OID      string
	Critical bool
}

// Message is one decoded LDAPMessage. Req is nil when the operation body could
// not be decoded or the operation has no fields the server reads; ReqErr then
// says why (ErrMalformed for a protocol error, ErrTooComplex for a filter or
// message over its caps).
type Message struct {
	ID       int32
	Tag      byte
	Controls []Control
	Req      any
	ReqErr   error
}

// BindRequest is the decoded bind. Version is the client's; the name and
// password are only ever held in memory for this one request.
type BindRequest struct {
	Version  int64
	Name     string
	Password string
	// Method is 0 for simple authentication and 1 for SASL.
	SASL bool
}

// SearchRequest is the decoded search.
type SearchRequest struct {
	Base      string
	Scope     int
	SizeLimit int
	TypesOnly bool
	Filter    *Filter
	Attrs     []string
}

// ExtendedRequest is the decoded extended operation (the name only).
type ExtendedRequest struct {
	OID string
}

// DecodeMessage decodes one frame as returned by ReadFrame. An error means the
// envelope cannot be trusted (no usable message id or operation tag) and the
// connection should be ended; an error in the operation body is reported in
// Message.ReqErr so the server can answer it.
func DecodeMessage(frame []byte) (*Message, error) {
	tag, body, rest, err := tlv(frame)
	if err != nil {
		return nil, err
	}
	if tag != tagSequence || len(rest) != 0 {
		return nil, ErrMalformed
	}
	elems := 1
	if err := walk(body, 1, &elems); err != nil {
		return nil, err
	}

	idTag, idVal, body, err := tlv(body)
	if err != nil || idTag != tagInteger {
		return nil, ErrMalformed
	}
	id, ok := parseInt(idVal)
	if !ok || id <= 0 || id > math.MaxInt32 {
		return nil, ErrMalformed
	}
	opTag, opVal, body, err := tlv(body)
	if err != nil {
		return nil, ErrMalformed
	}
	m := &Message{ID: int32(id), Tag: opTag}

	if len(body) > 0 {
		ctlTag, ctlVal, trailing, err := tlv(body)
		if err != nil || ctlTag != tagControls || len(trailing) != 0 {
			return nil, ErrMalformed
		}
		m.Controls, err = decodeControls(ctlVal)
		if err != nil {
			return nil, err
		}
	}

	switch opTag {
	case tagBindRequest:
		m.Req, m.ReqErr = decodeBind(opVal)
	case tagSearchRequest:
		m.Req, m.ReqErr = decodeSearch(opVal)
	case tagExtRequest:
		m.Req, m.ReqErr = decodeExtended(opVal)
	}
	return m, nil
}

func decodeControls(b []byte) ([]Control, error) {
	var out []Control
	for len(b) > 0 {
		tag, val, rest, err := tlv(b)
		if err != nil || tag != tagSequence {
			return nil, ErrMalformed
		}
		b = rest
		oidTag, oid, val, err := tlv(val)
		if err != nil || oidTag != tagOctetString || len(oid) > maxControlOIDBytes {
			return nil, ErrMalformed
		}
		c := Control{OID: string(oid)}
		if len(val) > 0 {
			t, v, _, err := tlv(val)
			if err != nil {
				return nil, ErrMalformed
			}
			if t == tagBoolean {
				crit, ok := parseBool(v)
				if !ok {
					return nil, ErrMalformed
				}
				c.Critical = crit
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func decodeBind(b []byte) (*BindRequest, error) {
	t, v, b, err := tlv(b)
	if err != nil || t != tagInteger {
		return nil, ErrMalformed
	}
	ver, ok := parseInt(v)
	if !ok {
		return nil, ErrMalformed
	}
	t, name, b, err := tlv(b)
	if err != nil || t != tagOctetString || len(name) > maxBindNameBytes {
		return nil, ErrMalformed
	}
	t, cred, b, err := tlv(b)
	if err != nil || len(b) != 0 {
		return nil, ErrMalformed
	}
	req := &BindRequest{Version: ver, Name: string(name)}
	switch t {
	case tagSimpleAuth:
		if len(cred) > maxBindPasswordBytes {
			return nil, ErrMalformed
		}
		req.Password = string(cred)
	case tagSASLAuth:
		req.SASL = true
	default:
		return nil, ErrMalformed
	}
	return req, nil
}

func decodeExtended(b []byte) (*ExtendedRequest, error) {
	t, name, _, err := tlv(b)
	if err != nil || t != tagExtRequestName || len(name) > maxExtendedNameBytes {
		return nil, ErrMalformed
	}
	return &ExtendedRequest{OID: string(name)}, nil
}

func decodeSearch(b []byte) (*SearchRequest, error) {
	var req SearchRequest
	t, base, b, err := tlv(b)
	if err != nil || t != tagOctetString || len(base) > maxBaseDNBytes {
		return nil, ErrMalformed
	}
	req.Base = string(base)

	t, v, b, err := tlv(b)
	if err != nil || t != tagEnumerated {
		return nil, ErrMalformed
	}
	scope, ok := parseInt(v)
	if !ok || scope < scopeBase || scope > scopeSub {
		return nil, ErrMalformed
	}
	req.Scope = int(scope)

	t, _, b, err = tlv(b) // derefAliases, ignored
	if err != nil || t != tagEnumerated {
		return nil, ErrMalformed
	}
	t, v, b, err = tlv(b)
	if err != nil || t != tagInteger {
		return nil, ErrMalformed
	}
	size, ok := parseInt(v)
	if !ok || size < 0 || size > maxSizeLimitValue {
		return nil, ErrMalformed
	}
	req.SizeLimit = int(size)

	t, _, b, err = tlv(b) // timeLimit, ignored: the server's own timeout applies
	if err != nil || t != tagInteger {
		return nil, ErrMalformed
	}
	t, v, b, err = tlv(b)
	if err != nil || t != tagBoolean {
		return nil, ErrMalformed
	}
	req.TypesOnly, ok = parseBool(v)
	if !ok {
		return nil, ErrMalformed
	}

	// The filter is one element; its parser takes the rest of this slice.
	f, b, err := parseFilter(b)
	if err != nil {
		return nil, err
	}
	req.Filter = f

	t, v, b, err = tlv(b)
	if err != nil || t != tagSequence || len(b) != 0 {
		return nil, ErrMalformed
	}
	for len(v) > 0 {
		var a []byte
		t, a, v, err = tlv(v)
		if err != nil || t != tagOctetString || len(a) > maxAttrNameBytes {
			return nil, ErrMalformed
		}
		if len(req.Attrs) >= maxSearchAttrs {
			return nil, ErrTooComplex
		}
		req.Attrs = append(req.Attrs, string(a))
	}
	return &req, nil
}

// Response encoding.

// resultBody is the LDAPResult fields: code, matchedDN (always empty, so no
// response is an oracle for the tree) and the diagnostic text.
func resultBody(code int, diag string) [][]byte {
	return [][]byte{encEnum(int64(code)), encOctet(""), encOctet(diag)}
}

func envelope(id int32, op []byte) []byte {
	return enc(tagSequence, encInt(int64(id)), op)
}

// encResult encodes a response with the given application tag.
func encResult(id int32, tag byte, code int, diag string) []byte {
	return envelope(id, enc(tag, resultBody(code, diag)...))
}

// encNotice is the Notice of Disconnection (RFC 4511 section 4.4.1).
func encNotice(code int, diag string) []byte {
	parts := append(resultBody(code, diag), encTaggedOctet(tagExtResponseName, oidNoticeOfDisconnection))
	return envelope(0, enc(tagExtResponse, parts...))
}

// encStartTLSOK answers a successful StartTLS request.
func encStartTLSOK(id int32) []byte {
	parts := append(resultBody(resSuccess, ""), encTaggedOctet(tagExtResponseName, oidStartTLS))
	return envelope(id, enc(tagExtResponse, parts...))
}

// attrValues is one attribute of a search result entry.
type attrValues struct {
	name   string
	values []string
}

func encEntry(id int32, dn string, attrs []attrValues, typesOnly bool) []byte {
	list := make([][]byte, 0, len(attrs))
	for _, a := range attrs {
		vals := make([][]byte, 0, len(a.values))
		if !typesOnly {
			for _, v := range a.values {
				vals = append(vals, encOctet(v))
			}
		}
		list = append(list, enc(tagSequence, encOctet(a.name), enc(tagSet, vals...)))
	}
	return envelope(id, enc(tagSearchEntry, encOctet(dn), enc(tagSequence, list...)))
}

// responseTag maps a request tag to the tag of its response, and says whether
// the request has one (unbind and abandon do not).
func responseTag(req byte) (byte, bool) {
	switch req {
	case tagBindRequest:
		return tagBindResponse, true
	case tagSearchRequest:
		return tagSearchDone, true
	case tagModifyRequest:
		return tagModifyResponse, true
	case tagAddRequest:
		return tagAddResponse, true
	case tagDelRequest:
		return tagDelResponse, true
	case tagModDNRequest:
		return tagModDNResponse, true
	case tagCompareRequest:
		return tagCompareResponse, true
	case tagExtRequest:
		return tagExtResponse, true
	}
	return 0, false
}
