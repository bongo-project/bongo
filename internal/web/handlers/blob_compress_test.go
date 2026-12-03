package handlers

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bongo-project/bongo/internal/store"
)

func compressibleBody(n int) []byte {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "Received: from mx%d.example.org; line %d of a long message body, repeated text\r\n", i%5, i)
	}
	return []byte(b.String()[:n])
}

// The peer endpoint serves raw bytes whatever the stored format, so a node on
// an older version can pull from one that compresses.
func TestBlobGetServesRawBytesOfCompressedBlob(t *testing.T) {
	bs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bs.SetCompress(true)
	data := compressibleBody(200 << 10)
	hash, err := bs.Put(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, disk, err := bs.Stat(hash); err != nil || disk >= int64(len(data)) {
		t.Fatalf("blob not stored compressed: disk %d, raw %d, %v", disk, len(data), err)
	}
	router := setupBlobRouter(bs)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/internal/blob/"+hash, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body, _ := io.ReadAll(w.Body)
	if !bytes.Equal(body, data) {
		t.Errorf("served %d bytes, want the %d raw bytes", len(body), len(data))
	}
}
