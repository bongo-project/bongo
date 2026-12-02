package cluster

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/store"
)

// plantLegacyBlob writes data at blobs/{aa}/{hash}, where an install from
// before the two-level fan-out kept it.
func plantLegacyBlob(t *testing.T, dir string, data []byte) string {
	t.Helper()
	h := sha256hex(data)
	p := filepath.Join(dir, "blobs", h[:2], h)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return h
}

// A peer serving a blob that sits at the legacy path answers the pull, and the
// puller stores it at the current path.
func TestBlobSyncServesAndFetchesLegacyPlacedBlob(t *testing.T) {
	remoteDir := t.TempDir()
	remote, err := store.NewBlobStore(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("legacy placed on the peer")
	hash := plantLegacyBlob(t, remoteDir, data)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc, err := remote.Get(hash)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		defer rc.Close()
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			buf := make([]byte, 4096)
			for {
				n, err := rc.Read(buf)
				if n > 0 {
					_, _ = w.Write(buf[:n])
				}
				if err != nil {
					break
				}
			}
		}
	}))
	defer srv.Close()

	localDir := t.TempDir()
	local, err := store.NewBlobStore(localDir)
	if err != nil {
		t.Fatal(err)
	}
	members := &mockMemberLister{members: []MemberInfo{{Name: "peer-1", HTTPAddr: srv.Listener.Addr().String()}}}
	syncer := NewBlobSyncer(local, members, testLogger())
	if err := syncer.EnsureBlob(hash); err != nil {
		t.Fatalf("EnsureBlob: %v", err)
	}
	if !local.Exists(hash) {
		t.Fatal("pulled blob missing")
	}
	if _, err := os.Stat(filepath.Join(localDir, "blobs", hash[:2], hash[2:4], hash)); err != nil {
		t.Fatalf("pulled blob not at the current path: %v", err)
	}
}

// A blob already present at the legacy path counts as local: no pull, and no
// second copy.
func TestBlobSyncLegacyPlacedBlobIsLocal(t *testing.T) {
	dir := t.TempDir()
	blobs, err := store.NewBlobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	hash := plantLegacyBlob(t, dir, []byte("already here, legacy"))
	// No members: a pull attempt would fail.
	syncer := NewBlobSyncer(blobs, &mockMemberLister{}, testLogger())
	if err := syncer.EnsureBlob(hash); err != nil {
		t.Fatalf("EnsureBlob for a legacy-placed local blob: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "blobs", hash[:2], hash[2:4], hash)); err == nil {
		t.Fatal("a second copy was written at the current path")
	}
}
