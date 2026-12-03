package main

import (
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
)

// A store that holds compressed blobs is measured on the raw messages, and
// the report says what the files really save.
func TestMeasureBlobsReadsCompressedBlobsAsRaw(t *testing.T) {
	text := []byte(strings.Repeat("Subject: hello world, a line that repeats\r\n", 2000))

	measure := func(compress bool) *compressSet {
		dir := t.TempDir()
		bs, err := store.NewBlobStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		bs.SetCompress(compress)
		hash, err := bs.Put(text)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := measureBlobs(dir, blobKinds{hash: blobKindMessage}, 4096)
		if err != nil {
			t.Fatal(err)
		}
		return rep.Compression["all"]
	}
	raw, packed := measure(false), measure(true)

	if raw.Raw != int64(len(text)) || packed.Raw != int64(len(text)) {
		t.Fatalf("raw sizes = %d and %d, want %d for both: a compressed file must be decoded first", raw.Raw, packed.Raw, len(text))
	}
	if raw.StoredCompressedFiles != 0 || raw.StoredBytes != int64(len(text)) {
		t.Errorf("raw store: %d compressed files, %d stored bytes", raw.StoredCompressedFiles, raw.StoredBytes)
	}
	if packed.StoredCompressedFiles != 1 || packed.StoredBytes >= int64(len(text))/2 {
		t.Errorf("compressed store: %d compressed files, %d stored bytes of %d raw", packed.StoredCompressedFiles, packed.StoredBytes, len(text))
	}
	if got := packed.StoredSavingPercent; got == nil || *got < 50 {
		t.Errorf("stored saving = %v, want over 50%%", got)
	}
	// The estimate is about the raw message either way, so it must not
	// recompress zstd bytes and report a saving of nothing.
	if packed.Zstd.Compressed != raw.Zstd.Compressed {
		t.Errorf("zstd estimate = %d on the compressed store, %d on the raw one", packed.Zstd.Compressed, raw.Zstd.Compressed)
	}
}
