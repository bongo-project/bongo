package main

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSizeBucket(t *testing.T) {
	tests := []struct {
		n    int64
		want int
	}{
		{0, 0}, {4095, 0}, {4096, 1}, {16383, 1}, {16384, 2}, {65535, 2}, {65536, 3}, {1 << 30, 3},
	}
	for _, tt := range tests {
		if got := sizeBucket(tt.n); got != tt.want {
			t.Errorf("sizeBucket(%d) = %d, want %d", tt.n, got, tt.want)
		}
	}
}

func TestEstimateRoundTripAndSaving(t *testing.T) {
	cs, err := newCompressors()
	if err != nil {
		t.Fatal(err)
	}
	defer cs.close()

	text := []byte(strings.Repeat("the quick brown fox jumps over the lazy dog. ", 400))
	random := make([]byte, 8192)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	var set compressSet
	for _, data := range [][]byte{text, random} {
		r, err := cs.estimate(data)
		if err != nil {
			t.Fatal(err)
		}
		set.add(r, roundUp(int64(len(data)), 4096), 4096)
	}
	set.finish()
	if set.Files != 2 || set.Raw != int64(len(text)+len(random)) {
		t.Fatalf("set = %+v", set)
	}
	for name, a := range map[string]algoFigures{"flate": set.Flate, "zstd": set.Zstd} {
		if a.SavingPercent == nil || *a.SavingPercent < 40 {
			t.Errorf("%s saving = %v, want a large saving from the repeated text", name, a.SavingPercent)
		}
		if a.CompressedAllocated%4096 != 0 || a.CompressedAllocated < a.Compressed {
			t.Errorf("%s compressed allocated = %d for %d, want whole blocks", name, a.CompressedAllocated, a.Compressed)
		}
		if a.CompressMBps == nil || a.DecompressMBps == nil {
			t.Errorf("%s has no speed", name)
		}
	}

	// Incompressible data saves nothing: any gain is under a few percent, and
	// the compressed copy is never smaller in whole blocks.
	var only compressSet
	r, err := cs.estimate(random)
	if err != nil {
		t.Fatal(err)
	}
	only.add(r, 8192, 4096)
	only.finish()
	for name, a := range map[string]algoFigures{"flate": only.Flate, "zstd": only.Zstd} {
		if a.SavingPercent == nil || *a.SavingPercent > 1 || *a.SavingPercent < -2 {
			t.Errorf("%s saving on random data = %v, want about 0", name, a.SavingPercent)
		}
		if a.SavingAllocatedPercent == nil || *a.SavingAllocatedPercent > 0 {
			t.Errorf("%s allocated saving on random data = %v, want none", name, a.SavingAllocatedPercent)
		}
	}
}

// TestSmallBlobsSaveNothingAllocated is the point of rounding to blocks: a
// 2 KiB blob compresses well but still takes a whole 4 KiB block.
func TestSmallBlobsSaveNothingAllocated(t *testing.T) {
	cs, err := newCompressors()
	if err != nil {
		t.Fatal(err)
	}
	defer cs.close()
	data := []byte(strings.Repeat("abc ", 512)) // 2 KiB
	r, err := cs.estimate(data)
	if err != nil {
		t.Fatal(err)
	}
	var set compressSet
	set.add(r, 4096, 4096)
	set.finish()
	if set.Zstd.SavingPercent == nil || *set.Zstd.SavingPercent < 90 {
		t.Errorf("apparent saving = %v, want over 90", set.Zstd.SavingPercent)
	}
	if got := *set.Zstd.SavingAllocatedPercent; got != 0 {
		t.Errorf("allocated saving = %v, want 0: the compressed blob still fills a block", got)
	}
}

func TestMeasureBlobs(t *testing.T) {
	root := t.TempDir()
	msgHash := strings.Repeat("a", 64)
	attHash := strings.Repeat("b", 64)
	strayHash := strings.Repeat("c", 64)
	if err := writeText(filepath.Join(root, "blobs", "aa", msgHash), strings.Repeat("Subject: hello world\r\n", 300)); err != nil {
		t.Fatal(err)
	}
	if err := writeText(filepath.Join(root, "blobs", "bb", attHash), strings.Repeat("x", 70_000)); err != nil {
		t.Fatal(err)
	}
	if err := writeText(filepath.Join(root, "blobs", "cc", strayHash), "tiny"); err != nil {
		t.Fatal(err)
	}
	if err := writeText(filepath.Join(root, "blobs", "tmp", "partial"), "ignored?"); err != nil {
		t.Fatal(err)
	}
	kinds := blobKinds{msgHash: blobKindMessage, attHash: blobKindAttach}
	rep, err := measureBlobs(root, kinds, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if rep.FanOutDirs != 4 {
		t.Errorf("fan-out dirs = %d, want 4 (aa, bb, cc, tmp)", rep.FanOutDirs)
	}
	var histFiles int64
	for _, b := range rep.Histogram {
		histFiles += b.Files
	}
	if histFiles != rep.Files {
		t.Errorf("histogram holds %d files, report %d", histFiles, rep.Files)
	}
	if rep.Histogram[3].Files != 1 || rep.Histogram[0].Files < 2 {
		t.Errorf("histogram = %+v", rep.Histogram)
	}
	if got := rep.Compression[blobKindMessage].Files; got != 1 {
		t.Errorf("message blobs = %d, want 1", got)
	}
	if got := rep.Compression[blobKindAttach].Files; got != 1 {
		t.Errorf("attachment blobs = %d, want 1", got)
	}
	if got := rep.Compression[blobKindOrphaned].Files; got != 2 {
		t.Errorf("unreferenced blobs = %d, want 2 (the stray and the staging file)", got)
	}
	if rep.Compression["all"].Files != rep.Files {
		t.Errorf("all = %d, files = %d", rep.Compression["all"].Files, rep.Files)
	}
	if rep.PerFileOverhead < 0 {
		t.Errorf("per-file overhead = %d", rep.PerFileOverhead)
	}
}

func writeText(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(text), 0o600)
}
