package backup

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
)

// A compressed blob goes into the backup as raw bytes, and a second run finds
// it present by size and does not copy it again.
func TestCopyBlobOfCompressedBlobWritesRawAndIsIdempotent(t *testing.T) {
	bs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bs.SetCompress(true)
	var sb strings.Builder
	for i := 0; sb.Len() < 150<<10; i++ {
		fmt.Fprintf(&sb, "X-Line: %d some repeated header text for the message body\r\n", i%13)
	}
	data := []byte(sb.String())
	hash, err := bs.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, disk, _ := bs.Stat(hash); disk >= int64(len(data)) {
		t.Fatalf("not compressed: disk %d raw %d", disk, len(data))
	}

	dir := t.TempDir()
	tr, err := openTree(mustResolve(t, dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	out, err := tr.copyBlob(bs, hash)
	if err != nil || out != blobCopied {
		t.Fatalf("first copy = %v, %v; want blobCopied", out, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(BlobPath(hash))))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("backup holds %d bytes, want the %d raw bytes (%v)", len(got), len(data), err)
	}
	out, err = tr.copyBlob(bs, hash)
	if err != nil || out != blobPresent {
		t.Errorf("second copy = %v, %v; want blobPresent (no re-copy)", out, err)
	}
}
