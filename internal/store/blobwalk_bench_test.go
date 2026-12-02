package store

import (
	"context"
	"fmt"
	"testing"
)

// BenchmarkBlobWalk walks a store of n small blobs, the work of one blob-GC
// pass minus the reference scan. The sizes double so the growth of the
// ns/op figure from one to the next is the growth of the walk:
//
//	go test -run '^$' -bench BlobWalk -benchtime 20x ./internal/store/
func BenchmarkBlobWalk(b *testing.B) {
	for _, n := range []int{5000, 10000, 20000} {
		b.Run(fmt.Sprintf("blobs=%d", n), func(b *testing.B) {
			bs, err := NewBlobStore(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			for i := range n {
				if _, err := bs.Put([]byte(fmt.Sprintf("benchmark blob %d", i))); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for range b.N {
				count := 0
				if err := bs.Walk(context.Background(), func(BlobInfo) error { count++; return nil }); err != nil {
					b.Fatal(err)
				}
				if count != n {
					b.Fatalf("walked %d blobs, want %d", count, n)
				}
			}
		})
	}
}
