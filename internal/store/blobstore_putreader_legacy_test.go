package store

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Restore writes blobs through PutReader. One already at the legacy path is a
// dedup hit: no second copy, mtime refreshed, counters untouched.
func TestPutReaderOfLegacyBlobIsDedupHit(t *testing.T) {
	bs := newTestBlobStore(t)
	data := "restored body"
	h := plantLegacy(t, bs, []byte(data), time.Now().Add(-3*time.Hour))
	before, _, _ := bs.Stats()

	got, size, err := bs.PutReader(strings.NewReader(data))
	if err != nil || got != h || size != int64(len(data)) {
		t.Fatalf("PutReader = %q %d %v", got, size, err)
	}
	if _, err := os.Stat(bs.blobPath(h)); !os.IsNotExist(err) {
		t.Fatalf("a second copy was written (err %v)", err)
	}
	if mt, _ := bs.ModTime(h); time.Since(mt) > time.Minute {
		t.Fatalf("mtime not refreshed: %v", mt)
	}
	if after, _, _ := bs.Stats(); after != before {
		t.Fatalf("a dedup hit changed the count: %d -> %d", before, after)
	}
}
