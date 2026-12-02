package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func plainMessage(body string) []byte {
	return []byte("From: a@example.test\r\nTo: b@example.test\r\nSubject: Hello\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n")
}

func TestMailIndexContent(t *testing.T) {
	bs, err := NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hash, err := bs.Put(plainMessage("pumpernickel and rye"))
	if err != nil {
		t.Fatal(err)
	}
	junkHash, err := bs.Put([]byte{0x00, 0xff, 0xfe})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		bs      *BlobStore
		meta    *bongov1.MailMeta
		want    error
		wantTxt string
	}{
		{"readable", bs, &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: hash}}, nil, "pumpernickel"},
		{"no raw hash", bs, &bongov1.MailMeta{}, ErrMailNoRawMessage, ""},
		{"blob missing", bs, &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: strings.Repeat("a", 64)}}, ErrMailBlobUnreadable, ""},
		{"nil blob store", nil, &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: hash}}, ErrMailBlobUnreadable, ""},
		{"binary junk", bs, &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: junkHash}}, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := MailIndexContent(tt.bs, tt.meta)
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if tt.want == nil && err != nil && !errors.Is(err, ErrMailUnparseable) {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(c.Body, tt.wantTxt) {
				t.Errorf("body = %q, want it to contain %q", c.Body, tt.wantTxt)
			}
		})
	}

	t.Run("body is capped", func(t *testing.T) {
		big, err := bs.Put(plainMessage(strings.Repeat("word ", MaxIndexedBodyBytes/4)))
		if err != nil {
			t.Fatal(err)
		}
		c, err := MailIndexContent(bs, &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: big}})
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Body) > MaxIndexedBodyBytes {
			t.Errorf("body = %d bytes, want at most %d", len(c.Body), MaxIndexedBodyBytes)
		}
	})
}

// BenchmarkMailIndexContent measures the blob read and MIME parse a tag change
// now pays per message, over text sizes spanning the storage plan's mix. A
// bulk tag change of N messages costs N times the figure.
func BenchmarkMailIndexContent(b *testing.B) {
	bs, err := NewBlobStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	for _, size := range []int{2 << 10, 20 << 10, 100 << 10, 1 << 20} {
		text := strings.Repeat("lorem ipsum dolor sit amet consectetur ", size/39+1)[:size]
		hash, err := bs.Put(plainMessage(text))
		if err != nil {
			b.Fatal(err)
		}
		meta := &bongov1.MailMeta{RawMessage: &bongov1.BlobRef{Hash: hash}}
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.SetBytes(int64(size))
			for b.Loop() {
				if _, err := MailIndexContent(bs, meta); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
