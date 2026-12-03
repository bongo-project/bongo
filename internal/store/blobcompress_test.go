package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// compressibleText returns n bytes of mail-like text that compresses well.
func compressibleText(n int) []byte {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "Received: from mx%d.example.org by mail.example.net; message %d of the thread\r\n", i%7, i)
		b.WriteString("The quick brown fox jumps over the lazy dog while the committee reviews the budget.\r\n")
	}
	return []byte(b.String()[:n])
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func newCompressingStore(t *testing.T) *BlobStore {
	t.Helper()
	bs := newTestBlobStore(t)
	bs.SetCompress(true)
	return bs
}

// onDiskCompressed reports whether the stored file starts with a valid header
// for its own name, read straight from disk.
func onDiskCompressed(t *testing.T, bs *BlobStore, hash string) (compressed bool, diskSize int64) {
	t.Helper()
	data, err := os.ReadFile(bs.blobPath(hash))
	if err != nil {
		t.Fatal(err)
	}
	_, ok := parseBlobHeader(data, hash)
	return ok, int64(len(data))
}

func readAll(t *testing.T, bs *BlobStore, hash string) []byte {
	t.Helper()
	rc, err := bs.Get(hash)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return got
}

func TestCompressedRoundTrip(t *testing.T) {
	tests := []struct {
		name           string
		data           []byte
		wantCompressed bool
	}{
		{"large text", compressibleText(256 << 10), true},
		{"exactly the minimum", compressibleText(minCompressSize), true},
		{"one byte under the minimum", compressibleText(minCompressSize - 1), false},
		{"random one MiB", nil, false},
		{"empty", []byte{}, false},
	}
	for _, mode := range []string{"Put", "PutReader"} {
		for _, tc := range tests {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				data := tc.data
				if tc.name == "random one MiB" {
					data = randomBytes(t, 1<<20)
				}
				bs := newCompressingStore(t)
				var hash string
				var err error
				retSize := int64(len(data))
				if mode == "Put" {
					hash, err = bs.Put(data)
				} else {
					hash, retSize, err = bs.PutReader(bytes.NewReader(data))
				}
				if err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(data)
				if hash != hex.EncodeToString(sum[:]) {
					t.Errorf("hash = %s, want sha256 of the raw bytes", hash)
				}
				if retSize != int64(len(data)) {
					t.Errorf("returned size = %d, want the raw size %d", retSize, len(data))
				}
				if got := readAll(t, bs, hash); !bytes.Equal(got, data) {
					t.Errorf("Get returned %d bytes, want the %d raw bytes", len(got), len(data))
				}
				if n, err := bs.Size(hash); err != nil || n != int64(len(data)) {
					t.Errorf("Size = %d, %v; want %d", n, err, len(data))
				}
				compressed, disk := onDiskCompressed(t, bs, hash)
				if compressed != tc.wantCompressed {
					t.Errorf("stored compressed = %v, want %v", compressed, tc.wantCompressed)
				}
				if compressed && disk > int64(len(data))/8*7 {
					t.Errorf("stored %d bytes of %d, policy allows at most 7/8", disk, len(data))
				}
				if !compressed && disk != int64(len(data)) {
					t.Errorf("raw file is %d bytes, want %d", disk, len(data))
				}
				if _, st, err := bs.Stat(hash); err != nil || st != disk {
					t.Errorf("Stat size = %d, %v; want the on-disk %d", st, err, disk)
				}
				tmp, _ := os.ReadDir(bs.tmpDir)
				if len(tmp) != 0 {
					t.Errorf("temp files left behind: %d", len(tmp))
				}
			})
		}
	}
}

func TestShouldCompressPolicy(t *testing.T) {
	tests := []struct {
		name        string
		raw, stored int64
		want        bool
	}{
		{"saves a lot", 100000, 20000, true},
		{"exactly seven eighths", 8000, 7000, true},
		{"just over seven eighths", 8000, 7001, false},
		{"under the minimum", 4095, 100, false},
		{"minimum", 4096, 100, true},
		{"incompressible", 100000, 100056, false},
		{"over the cap", maxCompressSize + 1, 10, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldCompress(tc.raw, tc.stored); got != tc.want {
				t.Errorf("shouldCompress(%d, %d) = %v, want %v", tc.raw, tc.stored, got, tc.want)
			}
		})
	}
}

// writeRawFile places content at the blob path of hash, as a legacy blob.
func writeRawFile(t *testing.T, bs *BlobStore, hash string, content []byte) {
	t.Helper()
	p := bs.blobPath(hash)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A raw blob is never mistaken for a compressed one, whatever it starts with.
func TestLegacyRawBlobsReadUnchanged(t *testing.T) {
	zstdStream := func() []byte {
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer enc.Close()
		return enc.EncodeAll(compressibleText(50000), nil)
	}()
	otherSum := sha256.Sum256([]byte("some other content"))
	forgedHeader := marshalBlobHeader(nil, otherSum, 50000)
	forged := append(append([]byte{}, forgedHeader...), zstdStream...)

	tests := []struct {
		name    string
		content []byte
	}{
		{"attachment that is a zstd file", zstdStream},
		{"starts with the header of another hash", forged},
		{"skippable frame without the tag", append([]byte{0x5B, 0x2A, 0x4D, 0x18, 48, 0, 0, 0}, make([]byte, 200)...)},
		{"shorter than the header", []byte("short")},
		{"plain text", compressibleText(9000)},
	}
	for _, compressOn := range []bool{false, true} {
		for _, tc := range tests {
			t.Run(fmt.Sprintf("compress=%v/%s", compressOn, tc.name), func(t *testing.T) {
				bs := newTestBlobStore(t)
				bs.SetCompress(compressOn)
				sum := sha256.Sum256(tc.content)
				hash := hex.EncodeToString(sum[:])
				writeRawFile(t, bs, hash, tc.content)

				if got := readAll(t, bs, hash); !bytes.Equal(got, tc.content) {
					t.Fatalf("Get changed a raw blob: got %d bytes, want %d", len(got), len(tc.content))
				}
				if n, err := bs.Size(hash); err != nil || n != int64(len(tc.content)) {
					t.Errorf("Size = %d, %v; want %d", n, err, len(tc.content))
				}
				if ok, err := bs.Verify(hash); err != nil || !ok {
					t.Errorf("Verify = %v, %v; want true", ok, err)
				}
			})
		}
	}
}

func TestCorruptCompressedBlobIsAnError(t *testing.T) {
	data := compressibleText(100000)
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	good := compressBytes(data, sum)
	if good == nil {
		t.Fatal("test data did not compress")
	}
	flipped := append([]byte{}, good...)
	flipped[len(flipped)/2] ^= 0xFF
	wrongSize := marshalBlobHeader(nil, sum, int64(len(data))+10)
	wrongSize = append(wrongSize, good[blobHeaderLen:]...)
	tooSmall := marshalBlobHeader(nil, sum, int64(len(data))-10)
	tooSmall = append(tooSmall, good[blobHeaderLen:]...)

	tests := []struct {
		name    string
		content []byte
	}{
		{"truncated frame", good[:len(good)/2]},
		{"header only", good[:blobHeaderLen]},
		{"flipped byte", flipped},
		{"raw size too large", wrongSize},
		{"raw size too small", tooSmall},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bs := newTestBlobStore(t)
			writeRawFile(t, bs, hash, tc.content)

			rc, err := bs.Get(hash)
			if err == nil {
				var got []byte
				got, err = io.ReadAll(rc)
				if cerr := rc.Close(); err == nil {
					err = cerr
				}
				if err == nil {
					t.Fatalf("read of a corrupt blob succeeded with %d bytes", len(got))
				}
			}
			if ok, err := bs.Verify(hash); err == nil && ok {
				t.Error("Verify accepted a corrupt blob")
			}
		})
	}
}

func TestDedupHitOnRawBlobStaysRaw(t *testing.T) {
	data := compressibleText(64 << 10)
	for _, mode := range []string{"Put", "PutReader"} {
		t.Run(mode, func(t *testing.T) {
			bs := newTestBlobStore(t)
			hash, err := bs.Put(data) // compression off: raw
			if err != nil {
				t.Fatal(err)
			}
			p := bs.blobPath(hash)
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(p)

			bs.SetCompress(true)
			var got string
			if mode == "Put" {
				got, err = bs.Put(data)
			} else {
				got, _, err = bs.PutReader(bytes.NewReader(data))
			}
			if err != nil || got != hash {
				t.Fatalf("second write = %q, %v", got, err)
			}
			after, _ := os.ReadFile(p)
			if !bytes.Equal(before, after) {
				t.Error("a dedup hit rewrote the existing raw blob")
			}
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if !fi.ModTime().After(old.Add(time.Hour)) {
				t.Errorf("mtime %v not refreshed", fi.ModTime())
			}
		})
	}
}

func TestPutReaderStatsGrowByStoredSize(t *testing.T) {
	bs := newCompressingStore(t)
	bs.seeded.Store(true)
	data := compressibleText(200 << 10)
	hash, size, err := bs.PutReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len(data)) {
		t.Errorf("size = %d, want raw %d", size, len(data))
	}
	_, disk := onDiskCompressed(t, bs, hash)
	if disk >= size {
		t.Fatalf("expected compression: disk %d, raw %d", disk, size)
	}
	count, total, known := bs.Stats()
	if !known || count != 1 || total != disk {
		t.Errorf("Stats = %d, %d, %v; want 1, %d (stored), true", count, total, known, disk)
	}
	// Delete takes the same figure off again.
	if err := bs.Delete(hash); err != nil {
		t.Fatal(err)
	}
	if _, total, _ := bs.Stats(); total != 0 {
		t.Errorf("total after delete = %d, want 0", total)
	}
	// Walk reports the on-disk size.
	hash, _, err = bs.PutReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	var walked int64
	if err := bs.Walk(t.Context(), func(bi BlobInfo) error { walked += bi.Size; return nil }); err != nil {
		t.Fatal(err)
	}
	if walked != disk {
		t.Errorf("Walk size = %d, want on-disk %d", walked, disk)
	}
	_ = hash
}

func TestVerifyBothFormats(t *testing.T) {
	bs := newCompressingStore(t)
	compressed, err := bs.Put(compressibleText(50000))
	if err != nil {
		t.Fatal(err)
	}
	rawData := randomBytes(t, 20000)
	raw, err := bs.Put(rawData)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := onDiskCompressed(t, bs, compressed); !ok {
		t.Fatal("expected the text blob to be compressed")
	}
	if ok, _ := onDiskCompressed(t, bs, raw); ok {
		t.Fatal("expected the random blob to be raw")
	}
	for name, h := range map[string]string{"compressed": compressed, "raw": raw} {
		if ok, err := bs.Verify(h); err != nil || !ok {
			t.Errorf("%s: Verify = %v, %v; want true", name, ok, err)
		}
	}

	// Tampered raw content.
	p := bs.blobPath(raw)
	b, _ := os.ReadFile(p)
	b[100] ^= 1
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := bs.Verify(raw); err == nil && ok {
		t.Error("tampered raw blob verified")
	}
	// Tampered compressed content: a different frame for the same header.
	other := compressibleText(50001)
	enc, _ := zstd.NewWriter(nil)
	sum := sha256.Sum256(compressibleText(50000))
	forged := marshalBlobHeader(nil, sum, int64(len(other)))
	forged = enc.EncodeAll(other, forged)
	if err := os.WriteFile(bs.blobPath(compressed), forged, 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := bs.Verify(compressed); err == nil && ok {
		t.Error("tampered compressed blob verified")
	}
}

func TestConcurrentCompressedAccess(t *testing.T) {
	bs := newCompressingStore(t)
	datas := [][]byte{compressibleText(300 << 10), compressibleText(70 << 10), randomBytes(t, 90<<10)}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				data := datas[(g+i)%len(datas)]
				var hash string
				var err error
				if i%2 == 0 {
					hash, err = bs.Put(data)
				} else {
					hash, _, err = bs.PutReader(bytes.NewReader(data))
				}
				if err != nil {
					errs <- err
					return
				}
				rc, err := bs.Get(hash)
				if err != nil {
					errs <- err
					return
				}
				got, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil || !bytes.Equal(got, data) {
					errs <- fmt.Errorf("goroutine %d round %d: read %d bytes, %v", g, i, len(got), err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestBlobReaderLifecycle(t *testing.T) {
	bs := newCompressingStore(t)
	data := compressibleText(80000)
	hash, err := bs.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := bs.Get(hash)
	if err != nil {
		t.Fatal(err)
	}
	// Partial read then close, repeatedly: a half-read decoder must be fit
	// for the next reader.
	buf := make([]byte, 100)
	if _, err := io.ReadFull(rc, buf); err != nil || !bytes.Equal(buf, data[:100]) {
		t.Fatalf("partial read: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
	if _, err := rc.Read(buf); err == nil {
		t.Error("Read after Close succeeded")
	}
	for range 5 {
		if got := readAll(t, bs, hash); !bytes.Equal(got, data) {
			t.Fatal("read after a half-read closed reader differs")
		}
	}
}

// Reads one byte at a time and with odd sizes see the same bytes, so IMAP
// partial fetch offsets cut the raw message.
func TestCompressedReadsAtOffsets(t *testing.T) {
	bs := newCompressingStore(t)
	data := compressibleText(100000)
	hash, _ := bs.Put(data)
	rc, err := bs.Get(hash)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if _, err := io.CopyN(io.Discard, rc, 12345); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 777)
	if _, err := io.ReadFull(rc, got); err != nil || !bytes.Equal(got, data[12345:12345+777]) {
		t.Fatalf("slice read: %v", err)
	}
}

func TestHeaderParse(t *testing.T) {
	sum := sha256.Sum256([]byte("x"))
	hash := hex.EncodeToString(sum[:])
	good := marshalBlobHeader(nil, sum, 1234)
	tests := []struct {
		name   string
		mutate func([]byte) []byte
		hash   string
		ok     bool
	}{
		{"valid", func(b []byte) []byte { return b }, hash, true},
		{"other hash asked", func(b []byte) []byte { return b }, strings.Repeat("a", 64), false},
		{"bad magic", func(b []byte) []byte { b[0] = 0; return b }, hash, false},
		{"bad length", func(b []byte) []byte { b[4] = 47; return b }, hash, false},
		{"bad tag", func(b []byte) []byte { b[15] = '2'; return b }, hash, false},
		{"short", func(b []byte) []byte { return b[:55] }, hash, false},
		{"absurd size", func(b []byte) []byte { binary.LittleEndian.PutUint64(b[48:], 1<<62); return b }, hash, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.mutate(append([]byte{}, good...))
			size, ok := parseBlobHeader(b, tc.hash)
			if ok != tc.ok || (ok && size != 1234) {
				t.Errorf("parse = %d, %v; want ok=%v", size, ok, tc.ok)
			}
		})
	}
}

func TestDecodeBlobFile(t *testing.T) {
	data := compressibleText(60000)
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	content := compressBytes(data, sum)
	raw, compressed, err := DecodeBlobFile(content, hash)
	if err != nil || !compressed || !bytes.Equal(raw, data) {
		t.Fatalf("compressed: %v %v", compressed, err)
	}
	raw, compressed, err = DecodeBlobFile(data, hash)
	if err != nil || compressed || !bytes.Equal(raw, data) {
		t.Fatalf("raw: %v %v", compressed, err)
	}
	if _, _, err := DecodeBlobFile(content[:len(content)-20], hash); !errors.Is(err, ErrBlobCorrupt) {
		t.Errorf("truncated err = %v, want ErrBlobCorrupt", err)
	}
}

// A compressed blob of any size leaves no temp file and a failed compression
// never leaves the second temp behind.
func TestPutReaderCleansTempFiles(t *testing.T) {
	bs := newCompressingStore(t)
	if _, _, err := bs.PutReader(&failingReader{data: compressibleText(10000), failAfter: 5000}); err == nil {
		t.Fatal("expected the read failure")
	}
	ents, _ := os.ReadDir(bs.tmpDir)
	if len(ents) != 0 {
		t.Errorf("temp files left: %d", len(ents))
	}
}

type failingReader struct {
	data      []byte
	failAfter int
	n         int
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.n >= r.failAfter {
		return 0, errors.New("boom")
	}
	k := copy(p, r.data[r.n:min(len(r.data), r.failAfter)])
	r.n += k
	return k, nil
}

func BenchmarkBlobGet(b *testing.B) {
	for _, size := range []int{2 << 10, 64 << 10, 1 << 20} {
		for _, compress := range []bool{false, true} {
			name := fmt.Sprintf("%dKiB/compress=%v", size>>10, compress)
			b.Run(name, func(b *testing.B) {
				bs, err := NewBlobStore(b.TempDir())
				if err != nil {
					b.Fatal(err)
				}
				bs.SetCompress(compress)
				hash, err := bs.Put(compressibleText(size))
				if err != nil {
					b.Fatal(err)
				}
				buf := make([]byte, size)
				b.SetBytes(int64(size))
				b.ResetTimer()
				for b.Loop() {
					rc, err := bs.Get(hash)
					if err != nil {
						b.Fatal(err)
					}
					if _, err := io.CopyBuffer(io.Discard, rc, buf); err != nil {
						b.Fatal(err)
					}
					_ = rc.Close()
				}
			})
		}
	}
}

// A header that records a small raw size in front of a frame that expands
// much further is a decompression bomb: every read path must stop one byte past
// the recorded size, fail, and never hand back more than the header claims.
func TestCompressedBlobBombIsBounded(t *testing.T) {
	tests := []struct {
		name     string
		claimed  int64
		expanded int
	}{
		{"4 KiB header over an 8 MiB frame", 4 << 10, 8 << 20},
		{"1 byte header over a 1 MiB frame", 1, 1 << 20},
		{"empty header over a 64 KiB frame", 0, 64 << 10},
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			frame := enc.EncodeAll(make([]byte, tc.expanded), nil)
			sum := sha256.Sum256([]byte(tc.name))
			hash := hex.EncodeToString(sum[:])
			content := append(marshalBlobHeader(nil, sum, tc.claimed), frame...)

			t.Run("Get", func(t *testing.T) {
				bs := newTestBlobStore(t)
				writeRawFile(t, bs, hash, content)
				rc, err := bs.Get(hash)
				if err != nil {
					t.Fatalf("Get: %v", err)
				}
				got, err := io.ReadAll(rc)
				if cerr := rc.Close(); cerr != nil {
					t.Errorf("Close: %v", cerr)
				}
				if !errors.Is(err, ErrBlobCorrupt) {
					t.Errorf("read err = %v, want ErrBlobCorrupt", err)
				}
				if int64(len(got)) > tc.claimed {
					t.Errorf("read returned %d bytes, more than the %d the header records", len(got), tc.claimed)
				}
				if ok, err := bs.Verify(hash); err == nil && ok {
					t.Error("Verify accepted the bomb")
				}
			})
			t.Run("DecodeBlobFile", func(t *testing.T) {
				raw, compressed, err := DecodeBlobFile(content, hash)
				if !errors.Is(err, ErrBlobCorrupt) {
					t.Errorf("err = %v, want ErrBlobCorrupt", err)
				}
				if !compressed {
					t.Error("compressed = false, want true")
				}
				if int64(len(raw)) > tc.claimed {
					t.Errorf("returned %d bytes, more than the %d the header records", len(raw), tc.claimed)
				}
				// A decode of the whole frame allocates at least the
				// expansion. Take the least of several calls, so a decoder
				// the pool dropped and rebuilt does not count.
				least := uint64(math.MaxUint64)
				for range 10 {
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					_, _, _ = DecodeBlobFile(content, hash)
					runtime.ReadMemStats(&after)
					least = min(least, after.TotalAlloc-before.TotalAlloc)
				}
				if least >= uint64(tc.expanded)/2 && tc.expanded >= 1<<20 {
					t.Errorf("decode allocated %d bytes for a %d-byte claim; the frame was decoded past the header's size", least, tc.claimed)
				}
			})
		})
	}
}
