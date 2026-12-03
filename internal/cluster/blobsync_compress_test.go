package cluster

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

// A blob pulled from a peer is stored in the receiver's own format and reads
// back identical, for every pairing of the two nodes' settings.
func TestBlobSyncPullAcrossCompressionSettings(t *testing.T) {
	var sb strings.Builder
	for i := 0; sb.Len() < 120<<10; i++ {
		fmt.Fprintf(&sb, "Subject: message %d\r\nBody line with repeated words and numbers %d\r\n", i, i%11)
	}
	data := []byte(sb.String())

	for _, remoteOn := range []bool{false, true} {
		for _, localOn := range []bool{false, true} {
			t.Run(fmt.Sprintf("remote=%v/local=%v", remoteOn, localOn), func(t *testing.T) {
				remote, err := store.NewBlobStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				remote.SetCompress(remoteOn)
				hash, err := remote.Put(data)
				if err != nil {
					t.Fatal(err)
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					rc, err := remote.Get(strings.TrimPrefix(r.URL.Path, "/internal/blob/"))
					if err != nil {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					defer rc.Close()
					_, _ = io.Copy(w, rc)
				}))
				defer srv.Close()

				local, err := store.NewBlobStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				local.SetCompress(localOn)
				members := &mockMemberLister{members: []MemberInfo{{Name: "peer", HTTPAddr: srv.Listener.Addr().String()}}}
				if err := NewBlobSyncer(local, members, testLogger()).EnsureBlob(hash); err != nil {
					t.Fatalf("EnsureBlob: %v", err)
				}
				rc, err := local.Get(hash)
				if err != nil {
					t.Fatal(err)
				}
				defer rc.Close()
				got, err := io.ReadAll(rc)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("pulled blob differs: %d bytes, %v", len(got), err)
				}
				_, disk, _ := local.Stat(hash)
				if localOn != (disk < int64(len(data))) {
					t.Errorf("local compress=%v but disk size %d of raw %d", localOn, disk, len(data))
				}
			})
		}
	}
}
