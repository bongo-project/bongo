// Package ldapd is a small read-only LDAPv3 server: a search-only directory
// for mail clients (address book lookups), served over LDAPS or after
// StartTLS. It is not a general LDAP server. Every operation that would write
// is refused and nothing is stored here.
//
// The BER decoder is written by hand rather than taken from go-asn1-ber. That
// library recurses with no depth limit, allocates a packet object for every
// element and takes its size limit from a package global that the LDAP client
// used for authentication also reads. Here the whole frame is bounded before
// anything is allocated, children are sub-slices of that one frame, and depth
// and element counts are limits of the walk itself.
package ldapd

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Bounds on what one request may be. A real search is well under 1 KiB.
const (
	// MaxFrameBytes is the largest LDAPMessage accepted, header included.
	MaxFrameBytes = 16 << 10
	// MaxDepth is the deepest constructed nesting inside the message
	// (the LDAPMessage SEQUENCE itself is depth 1).
	MaxDepth = 16
	// MaxElements is the number of TLV elements in one message.
	MaxElements = 512
)

// BER tags used by the protocol.
const (
	tagInteger     = 0x02
	tagOctetString = 0x04
	tagBoolean     = 0x01
	tagEnumerated  = 0x0a
	tagSequence    = 0x30
	tagSet         = 0x31
	tagControls    = 0xa0

	tagBindRequest     = 0x60
	tagBindResponse    = 0x61
	tagUnbindRequest   = 0x42
	tagSearchRequest   = 0x63
	tagSearchEntry     = 0x64
	tagSearchDone      = 0x65
	tagModifyRequest   = 0x66
	tagModifyResponse  = 0x67
	tagAddRequest      = 0x68
	tagAddResponse     = 0x69
	tagDelRequest      = 0x4a
	tagDelResponse     = 0x6b
	tagModDNRequest    = 0x6c
	tagModDNResponse   = 0x6d
	tagCompareRequest  = 0x6e
	tagCompareResponse = 0x6f
	tagAbandonRequest  = 0x50
	tagExtRequest      = 0x77
	tagExtResponse     = 0x78
)

// Errors from decoding. None of them carries input bytes.
var (
	// ErrMalformed is a structure the decoder refuses: truncated, indefinite
	// length, a length that outgrows its parent, high tag numbers, trailing
	// bytes or a wrong outer tag.
	ErrMalformed = errors.New("ldapd: malformed BER")
	// ErrFrameTooLarge is a frame over MaxFrameBytes.
	ErrFrameTooLarge = errors.New("ldapd: message too large")
	// ErrTooComplex is a message over the depth or element limit, or a filter
	// over its caps.
	ErrTooComplex = errors.New("ldapd: message too complex")
)

// readHeader parses the tag and length at the start of b. It returns the tag,
// the header size and the value length, and refuses a value longer than what
// is left of b, so a caller can slice b[hdr:hdr+n] without a further check.
func readHeader(b []byte) (tag byte, hdr, n int, err error) {
	if len(b) < 2 {
		return 0, 0, 0, ErrMalformed
	}
	tag = b[0]
	if tag&0x1f == 0x1f {
		// High tag numbers have no use in LDAP.
		return 0, 0, 0, ErrMalformed
	}
	l := b[1]
	var size uint64
	switch {
	case l < 0x80:
		hdr, size = 2, uint64(l)
	case l == 0x80:
		return 0, 0, 0, ErrMalformed // indefinite length
	default:
		k := int(l & 0x7f)
		if k > 4 || len(b) < 2+k {
			return 0, 0, 0, ErrMalformed
		}
		for i := range k {
			size = size<<8 | uint64(b[2+i])
		}
		hdr = 2 + k
	}
	if size > uint64(len(b)-hdr) { // #nosec G115 -- hdr <= len(b), so non-negative
		return 0, 0, 0, ErrMalformed
	}
	return tag, hdr, int(size), nil
}

// tlv splits one element off the front of b.
func tlv(b []byte) (tag byte, val, rest []byte, err error) {
	tag, hdr, n, err := readHeader(b)
	if err != nil {
		return 0, nil, nil, err
	}
	return tag, b[hdr : hdr+n], b[hdr+n:], nil
}

// ReadFrame reads one LDAPMessage from r: a SEQUENCE with a definite length of
// at most MaxFrameBytes in total. The length is checked before the buffer is
// allocated. The returned slice is the whole frame, header included.
func ReadFrame(r *bufio.Reader) ([]byte, error) {
	head, err := r.Peek(2)
	if err != nil {
		return nil, fmt.Errorf("reading frame header: %w", err)
	}
	if head[0] != tagSequence {
		return nil, ErrMalformed
	}
	hdr := 2
	var size uint64
	switch l := head[1]; {
	case l < 0x80:
		size = uint64(l)
	case l == 0x80:
		return nil, ErrMalformed
	default:
		k := int(l & 0x7f)
		if k > 4 {
			return nil, ErrMalformed
		}
		hdr = 2 + k
		full, err := r.Peek(hdr)
		if err != nil {
			return nil, fmt.Errorf("reading frame header: %w", err)
		}
		for i := range k {
			size = size<<8 | uint64(full[2+i])
		}
	}
	if size > uint64(MaxFrameBytes-hdr) {
		return nil, ErrFrameTooLarge
	}
	frame := make([]byte, hdr+int(size))
	if _, err := io.ReadFull(r, frame); err != nil {
		return nil, fmt.Errorf("reading frame: %w", err)
	}
	return frame, nil
}

// walk checks the structure of b, a run of sibling elements at the given
// depth: every header valid and inside its parent, constructed elements
// recursed into, at most MaxDepth levels and MaxElements elements for the
// whole message. It is linear in the size of b.
func walk(b []byte, depth int, elems *int) error {
	for len(b) > 0 {
		tag, val, rest, err := tlv(b)
		if err != nil {
			return err
		}
		*elems++
		if *elems > MaxElements {
			return ErrTooComplex
		}
		if tag&0x20 != 0 {
			if depth+1 > MaxDepth {
				return ErrTooComplex
			}
			if err := walk(val, depth+1, elems); err != nil {
				return err
			}
		}
		b = rest
	}
	return nil
}

// parseInt reads a BER INTEGER or ENUMERATED value of 1 to 8 bytes.
func parseInt(v []byte) (int64, bool) {
	if len(v) == 0 || len(v) > 8 {
		return 0, false
	}
	n := int64(v[0])
	if v[0]&0x80 != 0 {
		n -= 256 // sign extend
	}
	for _, c := range v[1:] {
		n = n<<8 | int64(c)
	}
	return n, true
}

// parseBool reads a BER BOOLEAN value (any non-zero byte is true).
func parseBool(v []byte) (bool, bool) {
	if len(v) != 1 {
		return false, false
	}
	return v[0] != 0, true
}

// Encoding.

// appendLength appends a definite length. n is the size of something already
// held in memory, so never negative.
func appendLength(b []byte, n int) []byte {
	if n < 0x80 {
		return append(b, byte(n&0x7f))
	}
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], uint64(n)) // #nosec G115 -- n is a slice length
	skip := 0
	for skip < len(raw)-1 && raw[skip] == 0 {
		skip++
	}
	return append(append(b, 0x80|byte(len(raw)-skip)), raw[skip:]...) // #nosec G115 -- at most 8
}

// enc builds one element from its already encoded parts.
func enc(tag byte, parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n+6)
	out = append(out, tag)
	out = appendLength(out, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func encOctet(s string) []byte { return enc(tagOctetString, []byte(s)) }

func encTaggedOctet(tag byte, s string) []byte { return enc(tag, []byte(s)) }

func encIntTag(tag byte, v int64) []byte {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], uint64(v)) // #nosec G115 -- two's complement is what BER wants
	// Drop leading bytes that are only sign extension of the next one.
	skip := 0
	for skip < len(raw)-1 {
		next := raw[skip+1]
		if (raw[skip] == 0x00 && next&0x80 == 0) || (raw[skip] == 0xff && next&0x80 != 0) {
			skip++
			continue
		}
		break
	}
	return enc(tag, raw[skip:])
}

func encInt(v int64) []byte  { return encIntTag(tagInteger, v) }
func encEnum(v int64) []byte { return encIntTag(tagEnumerated, v) }
