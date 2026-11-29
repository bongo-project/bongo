// Package backup writes and reads per-user account backups. The format is
// documented in docs/backup.md and does not depend on the on-disk layout of
// the data directory: keys are logical Pebble keys, blobs are named by their
// SHA-256.
package backup

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// FormatVersion is the manifest's format_version.
	FormatVersion = 1

	// Magic starts every key file.
	Magic = "BONGOBK1"

	// MaxKeyLen and MaxValueLen bound one record. The reader never sizes an
	// allocation from file input beyond these.
	MaxKeyLen   = 4 << 10
	MaxValueLen = 64 << 20

	// TimestampLayout names a backup run in its file names (UTC, sortable).
	TimestampLayout = "20060102T150405.000000000Z"
)

// ErrCorrupt is wrapped by every error that says a key file is damaged.
var ErrCorrupt = errors.New("backup key file is corrupt")

// KeyWriter writes the key file: the magic, then records of uvarint key
// length, key, uvarint value length and value.
type KeyWriter struct {
	w     io.Writer
	count int
	err   error
}

// NewKeyWriter writes the magic to w and returns a writer for the records.
func NewKeyWriter(w io.Writer) (*KeyWriter, error) {
	if _, err := io.WriteString(w, Magic); err != nil {
		return nil, fmt.Errorf("writing magic: %w", err)
	}
	return &KeyWriter{w: w}, nil
}

// Write appends one record.
func (kw *KeyWriter) Write(key, value []byte) error {
	if kw.err != nil {
		return kw.err
	}
	if len(key) == 0 || len(key) > MaxKeyLen {
		return fmt.Errorf("key length %d outside 1..%d", len(key), MaxKeyLen)
	}
	if len(value) > MaxValueLen {
		// No key text: keys carry addresses and folder names, and this
		// error reaches the log. The caller names the record kind.
		return fmt.Errorf("value is %d bytes, over %d", len(value), MaxValueLen)
	}
	var lenBuf [binary.MaxVarintLen64]byte
	for _, part := range [][]byte{key, value} {
		n := binary.PutUvarint(lenBuf[:], uint64(len(part)))
		if _, err := kw.w.Write(lenBuf[:n]); err != nil {
			kw.err = fmt.Errorf("writing record: %w", err)
			return kw.err
		}
		if _, err := kw.w.Write(part); err != nil {
			kw.err = fmt.Errorf("writing record: %w", err)
			return kw.err
		}
	}
	kw.count++
	return nil
}

// Count is the number of records written.
func (kw *KeyWriter) Count() int { return kw.count }

// KeyReader reads a key file.
type KeyReader struct {
	r *bufio.Reader
}

// NewKeyReader checks the magic and returns a reader for the records.
func NewKeyReader(r io.Reader) (*KeyReader, error) {
	br := bufio.NewReader(r)
	magic := make([]byte, len(Magic))
	if _, err := io.ReadFull(br, magic); err != nil {
		return nil, fmt.Errorf("reading magic: %w", errors.Join(ErrCorrupt, err))
	}
	if string(magic) != Magic {
		return nil, fmt.Errorf("magic %q: %w", magic, ErrCorrupt)
	}
	return &KeyReader{r: br}, nil
}

// Next returns the next record, or io.EOF after the last one. A record cut
// short or over a bound is an error wrapping ErrCorrupt.
func (kr *KeyReader) Next() (key, value []byte, err error) {
	klen, err := binary.ReadUvarint(kr.r)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil, io.EOF
		}
		return nil, nil, fmt.Errorf("reading key length: %w", errors.Join(ErrCorrupt, err))
	}
	if klen == 0 || klen > MaxKeyLen {
		return nil, nil, fmt.Errorf("key length %d: %w", klen, ErrCorrupt)
	}
	key = make([]byte, klen)
	if _, err := io.ReadFull(kr.r, key); err != nil {
		return nil, nil, fmt.Errorf("reading key: %w", errors.Join(ErrCorrupt, err))
	}
	vlen, err := binary.ReadUvarint(kr.r)
	if err != nil {
		return nil, nil, fmt.Errorf("reading value length: %w", errors.Join(ErrCorrupt, err))
	}
	if vlen > MaxValueLen {
		return nil, nil, fmt.Errorf("value length %d: %w", vlen, ErrCorrupt)
	}
	// The length is bounded above, but a tampered file can still claim a
	// large value it does not hold: read through a limited reader so memory
	// grows only with the bytes actually present.
	buf, err := io.ReadAll(io.LimitReader(kr.r, int64(vlen)))
	if err != nil {
		return nil, nil, fmt.Errorf("reading value: %w", errors.Join(ErrCorrupt, err))
	}
	if uint64(len(buf)) != vlen {
		return nil, nil, fmt.Errorf("value cut short: %w", ErrCorrupt)
	}
	return key, buf, nil
}
