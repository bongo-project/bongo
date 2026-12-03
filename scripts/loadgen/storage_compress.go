package main

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/bongo-project/bongo/internal/store"
)

// The blob store holds one file per content hash. This file measures what it
// costs beyond the bytes (block rounding, fan-out directories) and estimates,
// by compressing the blobs in memory, what compression would save. Nothing is
// written back: it is an estimate for deciding, not a change.

// sizeBuckets are the histogram bounds in bytes: under 4 KiB, 4 to 16 KiB, 16
// to 64 KiB, and larger.
var sizeBuckets = []struct {
	Label string
	Below int64
}{
	{"under 4 KiB", 4 << 10},
	{"4 to 16 KiB", 16 << 10},
	{"16 to 64 KiB", 64 << 10},
	{"64 KiB and over", 1<<62 - 1},
}

// sizeBucket returns the histogram index of a file of n bytes.
func sizeBucket(n int64) int {
	for i, b := range sizeBuckets {
		if n < b.Below {
			return i
		}
	}
	return len(sizeBuckets) - 1
}

// bucketReport is one histogram row.
type bucketReport struct {
	Label     string `json:"label"`
	Files     int64  `json:"files"`
	Apparent  int64  `json:"apparent_bytes"`
	Allocated int64  `json:"allocated_bytes"`
}

// algoFigures is one compressor's estimate over a set of blobs.
type algoFigures struct {
	Compressed int64 `json:"compressed_bytes"`
	// CompressedAllocated rounds every compressed blob up to a whole block,
	// which is what the disk would hold: a 2 KiB blob still takes 4 KiB.
	CompressedAllocated int64    `json:"compressed_allocated_bytes"`
	SavingPercent       *float64 `json:"saving_percent"`
	// SavingAllocatedPercent compares CompressedAllocated with the allocated
	// size the files have now, the saving a disk would actually see.
	SavingAllocatedPercent *float64 `json:"saving_allocated_percent"`
	CompressMBps           *float64 `json:"compress_mib_per_second"`
	DecompressMBps         *float64 `json:"decompress_mib_per_second"`
	compressNanos          int64
	decompressNanos        int64
}

// compressSet is the estimate for one set of blobs (all, messages, attachments).
type compressSet struct {
	Files        int64       `json:"files"`
	Raw          int64       `json:"raw_bytes"`
	RawAllocated int64       `json:"raw_allocated_bytes"`
	Flate        algoFigures `json:"flate"`
	Zstd         algoFigures `json:"zstd"`

	// What the files really are on disk. A blob the server stored compressed
	// is decoded before it is estimated, so Raw and the estimates above are
	// always about the raw message; these fields say how much of that the
	// store already saves.
	StoredCompressedFiles int64 `json:"stored_compressed_files"`
	StoredBytes           int64 `json:"stored_bytes"`
	StoredAllocated       int64 `json:"stored_allocated_bytes"`
	// StoredSavingPercent is raw against what is on disk; the allocated
	// figure rounds both to blocks.
	StoredSavingPercent          *float64 `json:"stored_saving_percent"`
	StoredSavingAllocatedPercent *float64 `json:"stored_saving_allocated_percent"`
}

// finish fills the derived percentages and rates.
func (c *compressSet) finish() {
	c.StoredSavingPercent = savingPercent(c.Raw, c.StoredBytes)
	c.StoredSavingAllocatedPercent = savingPercent(c.RawAllocated, c.StoredAllocated)
	for _, a := range []*algoFigures{&c.Flate, &c.Zstd} {
		a.SavingPercent = savingPercent(c.Raw, a.Compressed)
		a.SavingAllocatedPercent = savingPercent(c.RawAllocated, a.CompressedAllocated)
		a.CompressMBps = mbPerSecond(c.Raw, float64(a.compressNanos)/1e9)
		a.DecompressMBps = mbPerSecond(c.Raw, float64(a.decompressNanos)/1e9)
	}
}

// blobReport is everything measured about one shape's blob store.
type blobReport struct {
	BlockSize int64 `json:"filesystem_block_size"`
	Files     int64 `json:"files"`
	Apparent  int64 `json:"apparent_bytes"`
	Allocated int64 `json:"allocated_bytes"`
	// PerFileOverhead is allocated less apparent over the blob files: block
	// rounding and file system metadata inside the blocks.
	PerFileOverhead int64 `json:"per_file_overhead_bytes"`
	// FanOutDirs counts the directories under blobs/ (the two-hex-digit
	// fan-out and the staging directory); FanOutAllocated is what they take.
	FanOutDirs      int64          `json:"fan_out_dirs"`
	FanOutAllocated int64          `json:"fan_out_allocated_bytes"`
	Histogram       []bucketReport `json:"size_histogram"`
	// Compression is keyed all, message, attachment and unreferenced.
	Compression map[string]*compressSet `json:"compression"`
	// Workers is how many blobs were compressed at once. The rates divide by
	// the time each call took, so they are per-thread figures.
	Workers int `json:"compression_workers"`
}

// compressors holds the shared encoders. zstd's EncodeAll and DecodeAll are
// safe for concurrent use; flate writers are pooled.
type compressors struct {
	zenc  *zstd.Encoder
	zdec  *zstd.Decoder
	fpool sync.Pool
}

func newCompressors() (*compressors, error) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		return nil, fmt.Errorf("zstd encoder: %w", err)
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, fmt.Errorf("zstd decoder: %w", err)
	}
	return &compressors{zenc: enc, zdec: dec}, nil
}

func (c *compressors) close() {
	_ = c.zenc.Close()
	c.zdec.Close()
}

func (c *compressors) deflate(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, _ := c.fpool.Get().(*flate.Writer)
	if w == nil {
		var err error
		if w, err = flate.NewWriter(&buf, flate.DefaultCompression); err != nil {
			return nil, fmt.Errorf("flate writer: %w", err)
		}
	} else {
		w.Reset(&buf)
	}
	if _, err := w.Write(data); err != nil {
		return nil, fmt.Errorf("flate: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("flate: %w", err)
	}
	c.fpool.Put(w)
	return buf.Bytes(), nil
}

func inflate(comp []byte, size int) ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(comp))
	b := bytes.NewBuffer(make([]byte, 0, size))
	// The input is what deflate just made of size bytes, so one byte more is
	// already a failure; the limit keeps a damaged stream from growing.
	if _, err := io.Copy(b, io.LimitReader(r, int64(size)+1)); err != nil {
		return nil, fmt.Errorf("inflate: %w", err)
	}
	return b.Bytes(), r.Close()
}

// blobResult is what compressing one blob gave.
type blobResult struct {
	raw                       int64
	flate, zstd               int64
	flateNanos, flateDecNanos int64
	zstdNanos, zstdDecNanos   int64
}

// estimate compresses and decompresses one blob with both algorithms and
// checks the round trip.
func (c *compressors) estimate(data []byte) (blobResult, error) {
	r := blobResult{raw: int64(len(data))}
	t0 := time.Now()
	fc, err := c.deflate(data)
	r.flateNanos = time.Since(t0).Nanoseconds()
	if err != nil {
		return r, err
	}
	t0 = time.Now()
	fd, err := inflate(fc, len(data))
	r.flateDecNanos = time.Since(t0).Nanoseconds()
	if err != nil {
		return r, err
	}
	if !bytes.Equal(fd, data) {
		return r, errors.New("flate round trip differs")
	}
	t0 = time.Now()
	zc := c.zenc.EncodeAll(data, nil)
	r.zstdNanos = time.Since(t0).Nanoseconds()
	t0 = time.Now()
	zd, err := c.zdec.DecodeAll(zc, nil)
	r.zstdDecNanos = time.Since(t0).Nanoseconds()
	if err != nil {
		return r, fmt.Errorf("zstd decode: %w", err)
	}
	if !bytes.Equal(zd, data) {
		return r, errors.New("zstd round trip differs")
	}
	r.flate, r.zstd = int64(len(fc)), int64(len(zc))
	return r, nil
}

// add counts one blob in the set. allocated is what the file takes now and
// block the file system block size compressed copies would be rounded to.
func (c *compressSet) add(r blobResult, allocated, block int64) {
	c.Files++
	c.Raw += r.raw
	c.RawAllocated += allocated
	c.Flate.Compressed += r.flate
	c.Flate.CompressedAllocated += roundUp(r.flate, block)
	c.Flate.compressNanos += r.flateNanos
	c.Flate.decompressNanos += r.flateDecNanos
	c.Zstd.Compressed += r.zstd
	c.Zstd.CompressedAllocated += roundUp(r.zstd, block)
	c.Zstd.compressNanos += r.zstdNanos
	c.Zstd.decompressNanos += r.zstdDecNanos
}

// noteStored counts what one blob file takes on disk, as stored.
func (c *compressSet) noteStored(size, allocated int64, compressed bool) {
	c.StoredBytes += size
	c.StoredAllocated += allocated
	if compressed {
		c.StoredCompressedFiles++
	}
}

// measureBlobs walks dataDir/blobs, reports the per-file and fan-out
// overhead and the size histogram, and estimates compression, split by what
// kinds says each blob is. block is the file system block size.
func measureBlobs(dataDir string, kinds blobKinds, block int64) (*blobReport, error) {
	root := filepath.Join(dataDir, "blobs")
	rep := &blobReport{BlockSize: block, Compression: map[string]*compressSet{}}
	for _, b := range sizeBuckets {
		rep.Histogram = append(rep.Histogram, bucketReport{Label: b.Label})
	}
	type job struct {
		path      string
		kind      string
		allocated int64
		size      int64
	}
	var jobs []job
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		alloc, known := fileAllocated(info)
		if !known {
			alloc = info.Size()
		}
		if d.IsDir() {
			if path != root {
				rep.FanOutDirs++
				rep.FanOutAllocated += alloc
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rep.Files++
		rep.Apparent += info.Size()
		rep.Allocated += alloc
		rep.PerFileOverhead += alloc - info.Size()
		i := sizeBucket(info.Size())
		rep.Histogram[i].Files++
		rep.Histogram[i].Apparent += info.Size()
		rep.Histogram[i].Allocated += alloc
		jobs = append(jobs, job{path, kinds.kindOf(filepath.Base(path)), alloc, info.Size()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk blobs: %w", err)
	}
	// Stable order so a rerun reads the same blobs in the same order.
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].path < jobs[j].path })

	cs, err := newCompressors()
	if err != nil {
		return nil, err
	}
	defer cs.close()
	for _, k := range []string{"all", blobKindMessage, blobKindAttach, blobKindOrphaned} {
		rep.Compression[k] = &compressSet{}
	}
	rep.Workers = max(1, min(4, runtime.GOMAXPROCS(0)))
	var (
		mu       sync.Mutex
		firstErr atomic.Pointer[error]
		wg       sync.WaitGroup
		next     atomic.Int64
	)
	for range rep.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for firstErr.Load() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(jobs) {
					return
				}
				j := jobs[i]
				data, err := os.ReadFile(j.path)
				var res blobResult
				var stored bool
				if err == nil {
					// The store's own parser decides whether the file is
					// compressed; a copy of it here could drift.
					data, stored, err = store.DecodeBlobFile(data, filepath.Base(j.path))
				}
				if err == nil {
					res, err = cs.estimate(data)
				}
				if err == nil {
					rawAllocated := j.allocated
					if stored {
						rawAllocated = roundUp(int64(len(data)), block)
					}
					mu.Lock()
					for _, set := range []*compressSet{rep.Compression["all"], rep.Compression[j.kind]} {
						set.add(res, rawAllocated, block)
						set.noteStored(j.size, j.allocated, stored)
					}
					mu.Unlock()
				}
				if err != nil {
					err = fmt.Errorf("blob %s: %w", filepath.Base(j.path), err)
					firstErr.CompareAndSwap(nil, &err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if e := firstErr.Load(); e != nil {
		return nil, *e
	}
	for _, c := range rep.Compression {
		c.finish()
	}
	return rep, nil
}
