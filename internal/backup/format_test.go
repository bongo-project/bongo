package backup

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestKeyFileRoundTrip(t *testing.T) {
	recs := []struct{ k, v string }{
		{"/user/u1/profile", "profile-bytes"},
		{"/user/u1/mail/g1", ""},
		{"/user/u1/x", strings.Repeat("v", 70000)},
	}
	var buf bytes.Buffer
	kw, err := NewKeyWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if err := kw.Write([]byte(r.k), []byte(r.v)); err != nil {
			t.Fatal(err)
		}
	}
	if kw.Count() != len(recs) {
		t.Fatalf("count = %d", kw.Count())
	}
	kr, err := NewKeyReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		k, v, err := kr.Next()
		if err != nil || string(k) != r.k || string(v) != r.v {
			t.Fatalf("got %q %d bytes %v, want %q", k, len(v), err, r.k)
		}
	}
	if _, _, err := kr.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("end: %v", err)
	}
}

func uv(n uint64) []byte {
	b := make([]byte, binary.MaxVarintLen64)
	return b[:binary.PutUvarint(b, n)]
}

func TestKeyReaderRefusesDamage(t *testing.T) {
	valid := func() []byte {
		var b bytes.Buffer
		kw, _ := NewKeyWriter(&b)
		_ = kw.Write([]byte("/user/u1/profile"), []byte("value"))
		return b.Bytes()
	}()
	tests := []struct {
		name string
		data []byte
	}{
		{"empty file", nil},
		{"wrong magic", append([]byte("NOTMAGIC"), valid[len(Magic):]...)},
		{"truncated key", valid[:len(Magic)+5]},
		{"truncated value", valid[:len(valid)-2]},
		{"missing value length", valid[:len(Magic)+1+len("/user/u1/profile")]},
		{"zero key length", append([]byte(Magic), uv(0)...)},
		{"oversized key", append([]byte(Magic), uv(MaxKeyLen+1)...)},
		{"oversized value", append(append(append([]byte(Magic), uv(1)...), 'k'), uv(MaxValueLen+1)...)},
		{"huge claimed value, little data", append(append(append([]byte(Magic), uv(1)...), 'k'), append(uv(MaxValueLen), 'x')...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kr, err := NewKeyReader(bytes.NewReader(tt.data))
			if err == nil {
				_, _, err = kr.Next()
			}
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v, want ErrCorrupt", err)
			}
		})
	}
}

func TestKeyWriterRefusesOversize(t *testing.T) {
	kw, _ := NewKeyWriter(io.Discard)
	if err := kw.Write(make([]byte, MaxKeyLen+1), nil); err == nil {
		t.Error("oversized key accepted")
	}
	if err := kw.Write(nil, nil); err == nil {
		t.Error("empty key accepted")
	}
}
