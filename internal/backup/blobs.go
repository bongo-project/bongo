package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"

	"github.com/bongo-project/bongo/internal/store"
)

// BlobSource reads blobs of the live server by hash. *store.BlobStore
// implements it.
type BlobSource interface {
	Get(hash string) (io.ReadCloser, error)
	Size(hash string) (int64, error)
}

// BlobPath is the path of a blob inside a backup directory, relative to its
// root. The format defines it; it is not the layout of the data directory.
func BlobPath(hash string) string { return path.Join(blobsDir, hash[:2], hash) }

type blobOutcome int

const (
	blobCopied blobOutcome = iota
	blobPresent
	blobMissing
	blobCorrupt
)

// copyBlob puts one blob into the backup directory unless it is already
// there. Only finished files carry the final name (the copy goes through a
// temporary name and a rename), so a name that exists is normally a complete
// blob. It is taken as present only when its size equals the source's; a
// file of another size (truncated, or planted) is replaced by a fresh copy.
// The size check is cheap and catches the common damage; it is not a hash
// check, which is restore's job: restore must hash every blob it reads.
// The stream is hashed while it is copied and the blob is refused unless its
// SHA-256 is its name. A blob the server no longer has (the GC may take one
// that was expunged after the snapshot) is reported as missing, not an error.
func (t *tree) copyBlob(src BlobSource, hash string) (blobOutcome, error) {
	if !store.IsValidHash(hash) {
		return blobCorrupt, nil
	}
	final := BlobPath(hash)
	info, err := t.root.Lstat(final)
	switch {
	case err == nil && info.Mode().IsRegular():
		size, serr := src.Size(hash)
		switch {
		case serr == nil && size == info.Size():
			return blobPresent, nil
		case serr != nil && (errors.Is(serr, store.ErrNotFound) || errors.Is(serr, fs.ErrNotExist)):
			// The server no longer has it, so there is nothing to compare
			// with or copy; the earlier copy is kept and restore verifies it.
			return blobPresent, nil
		case serr != nil:
			return blobCorrupt, fmt.Errorf("sizing blob: %w", serr)
		}
		// Size differs: fall through to a fresh copy, which replaces it.
	case err == nil:
		return blobCorrupt, fmt.Errorf("%s in the backup directory is not a regular file", final)
	case !errors.Is(err, fs.ErrNotExist):
		return blobCorrupt, fmt.Errorf("checking blob: %w", err)
	}

	rc, err := src.Get(hash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return blobMissing, nil
		}
		return blobCorrupt, fmt.Errorf("opening blob: %w", err)
	}
	defer rc.Close()

	if err := t.ensureDir(path.Dir(final), true); err != nil {
		return blobCorrupt, err
	}
	st, err := t.stage(final)
	if err != nil {
		return blobCorrupt, err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(st, h), rc); err != nil {
		st.Abort()
		return blobCorrupt, fmt.Errorf("copying blob: %w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != hash {
		st.Abort()
		return blobCorrupt, nil
	}
	if err := st.Commit(); err != nil {
		return blobCorrupt, err
	}
	return blobCopied, nil
}

// copyBlobs copies every hash, checking ctx and free space between blobs. A
// blob that fails its hash check is counted as corrupt and left out; a
// failure to write, a cancelled context or low disk aborts the run.
func (t *tree) copyBlobs(ctx context.Context, src BlobSource, hashes []string, low func() bool) (copied, missing, corrupt []string, err error) {
	for _, h := range hashes {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		if low != nil && low() {
			return nil, nil, nil, ErrLowDisk
		}
		out, err := t.copyBlob(src, h)
		if err != nil {
			return nil, nil, nil, err
		}
		switch out {
		case blobCopied:
			copied = append(copied, h)
		case blobMissing:
			missing = append(missing, h)
		case blobCorrupt:
			corrupt = append(corrupt, h)
		case blobPresent:
		}
	}
	return copied, missing, corrupt, nil
}
