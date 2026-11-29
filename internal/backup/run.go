package backup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"
	"time"
)

// ErrBusy means a backup is already running on this node.
var ErrBusy = errors.New("a backup is already running on this node")

// ErrLowDisk means the backup directory's filesystem or the data
// directory's is below the server's free-space threshold. A run refuses to
// start, or stops between blobs, and writes no manifest.
var ErrLowDisk = errors.New("not enough free disk space for a backup")

// Manifest describes one complete backup run. Its presence marks the run
// complete: the key file and every blob it names are written before it.
type Manifest struct {
	FormatVersion int    `json:"format_version"`
	UserID        string `json:"user_id"`
	Address       string `json:"address"`
	CreatedAt     string `json:"created_at"`
	AppliedIndex  uint64 `json:"applied_index"`
	KeyCount      int    `json:"key_count"`
	BlobCount     int    `json:"blob_count"`
	BlobsCopied   int    `json:"blobs_copied"`
	BlobsMissing  int    `json:"blobs_missing"`
	BlobsCorrupt  int    `json:"blobs_corrupt"`
	// RecordsSkipped counts records of the account that could not be read
	// and are not in the key file (today: its own address record).
	RecordsSkipped int    `json:"records_skipped"`
	KeyFile        string `json:"key_file"`
	KeyFileSHA256  string `json:"key_file_sha256"`
}

// SnapshotSource takes the point-in-time view a run reads. The returned
// close func must be called once the run is done with the snapshot.
type SnapshotSource func() (snap Snapshot, closeFn func() error)

// Runner runs backups. It allows one run at a time.
type Runner struct {
	// Snapshot takes the snapshot a run reads.
	Snapshot SnapshotSource
	// Blobs is the live blob store.
	Blobs BlobSource
	// Forbidden are the server's data directories; a backup directory may not
	// be one of them or inside one.
	Forbidden []string
	Logger    *slog.Logger
	// LowDisk, when set, reports whether free space is too low to go on; it
	// is given the resolved backup directory. Checked before the run starts
	// and between blobs. See LowDiskCheck.
	LowDisk func(target string) bool

	sem chan struct{}

	// afterSnapshot, when set, runs after the snapshot is taken and before the
	// scan, so a test can force a write the backup must not see.
	afterSnapshot func()
	// beforeBlobs, when set, runs after the snapshot is closed and before the
	// first blob is copied.
	beforeBlobs func()
	now         func() time.Time
}

// NewRunner returns a Runner.
func NewRunner(snap SnapshotSource, blobs BlobSource, forbidden []string, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{Snapshot: snap, Blobs: blobs, Forbidden: forbidden, Logger: logger, sem: make(chan struct{}, 1)}
}

func (r *Runner) tryAcquire() bool {
	select {
	case r.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *Runner) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Run backs up the account named by who (a primary address or a user id) into
// dir. The account stays online: everything is read from one snapshot.
func (r *Runner) Run(ctx context.Context, dir, who string) (*Manifest, error) {
	if !r.tryAcquire() {
		return nil, ErrBusy
	}
	defer func() { <-r.sem }()
	started := r.clock()

	v, err := validateDir(dir, true, r.Forbidden...)
	if err != nil {
		return nil, err
	}
	low := func() bool { return r.LowDisk != nil && r.LowDisk(v.path) }
	if low() {
		return nil, ErrLowDisk
	}
	t, err := openTree(v, true)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	unlock, err := t.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return r.runLocked(ctx, t, who, started, low)
}

// runLocked is the body of a run. The caller holds the runner's semaphore and
// the directory lock and has opened the tree; restore's replace mode calls it
// to save the current account before it changes anything.
func (r *Runner) runLocked(ctx context.Context, t *tree, who string, started time.Time, low func() bool) (*Manifest, error) {
	// The snapshot is closed as soon as the keys are read: while it is open
	// Pebble keeps every file it can see, and copying blobs can take hours.
	snap, closeFn := r.Snapshot()
	snapOpen := true
	closeSnap := func() {
		if snapOpen {
			snapOpen = false
			if err := closeFn(); err != nil {
				r.Logger.Warn("backup: closing snapshot failed", "error", err)
			}
		}
	}
	defer closeSnap()
	if r.afterSnapshot != nil {
		r.afterSnapshot()
	}

	userID, _, err := Resolve(snap, who)
	if err != nil {
		return nil, err
	}
	if !safeID(userID) {
		return nil, fmt.Errorf("%w: user id cannot name a directory", ErrUserNotFound)
	}
	appliedIndex := readAppliedIndex(snap)

	stamp := started.UTC().Format(TimestampLayout)
	userDir := path.Join(usersDir, userID)
	if err := t.ensureDir(userDir, true); err != nil {
		return nil, err
	}
	keyName := path.Join(userDir, "keys-"+stamp+".bkv")
	manifestName := path.Join(userDir, "manifest-"+stamp+".json")

	// Records go to a temporary file first; it gets its final name only after
	// the blobs are in place.
	st, err := t.stage(keyName)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			st.Abort()
		}
	}()
	sum := sha256.New()
	kw, err := NewKeyWriter(io.MultiWriter(st, sum))
	if err != nil {
		return nil, err
	}
	col, err := Collect(snap, userID, kw.Write)
	if err != nil {
		return nil, fmt.Errorf("collecting keys: %w", err)
	}
	closeSnap()
	if col.AddressSkipped > 0 {
		r.Logger.Warn("backup: skipped undecodable records", "user_id", userID, "kind", "address",
			"count", col.AddressSkipped, "own", col.AddressSkippedOwn)
	}
	if r.beforeBlobs != nil {
		r.beforeBlobs()
	}

	copied, missing, corrupt, err := t.copyBlobs(ctx, r.Blobs, col.Blobs, low)
	if err != nil {
		if errors.Is(err, ErrLowDisk) {
			r.Logger.Warn("backup: stopped, disk space low; no manifest written", "user_id", userID)
		}
		return nil, fmt.Errorf("copying blobs: %w", err)
	}
	if len(missing) > 0 {
		r.Logger.Warn("backup: blobs no longer on this node", "user_id", userID, "count", len(missing))
	}
	if len(corrupt) > 0 {
		r.Logger.Error("backup: blobs refused, content does not match their name", "user_id", userID, "count", len(corrupt))
	}

	if err := st.Commit(); err != nil {
		return nil, err
	}
	committed = true

	m := &Manifest{
		FormatVersion:  FormatVersion,
		UserID:         userID,
		Address:        col.Address,
		CreatedAt:      started.UTC().Format(time.RFC3339Nano),
		KeyCount:       kw.Count(),
		BlobCount:      len(col.Blobs),
		BlobsCopied:    len(copied),
		BlobsMissing:   len(missing),
		BlobsCorrupt:   len(corrupt),
		RecordsSkipped: col.AddressSkippedOwn,
		KeyFile:        path.Base(keyName),
		KeyFileSHA256:  hex.EncodeToString(sum.Sum(nil)),
	}
	m.AppliedIndex = appliedIndex
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding manifest: %w", err)
	}
	if err := t.writeAtomic(manifestName, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))
		return err
	}); err != nil {
		return nil, err
	}

	r.Logger.Info("backup: finished", "user_id", userID, "keys", m.KeyCount, "blobs", m.BlobCount,
		"blobs_copied", m.BlobsCopied, "blobs_missing", m.BlobsMissing, "blobs_corrupt", m.BlobsCorrupt,
		"applied_index", m.AppliedIndex, "duration", r.clock().Sub(started).String())
	return m, nil
}

// safeID reports whether id can be one path element.
func safeID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\\x00")
}

// readAppliedIndex reads the last applied Raft index from the snapshot, or 0.
func readAppliedIndex(snap Snapshot) uint64 {
	v, err := snap.Get([]byte("/system/raft/applied_index"))
	if err != nil || len(v) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

// LowDiskCheck builds a Runner.LowDisk func from the server's free-space
// settings: dataLow is the data directory monitor's verdict (nil means never
// low), and the backup directory is low when free(target) is below minFree.
// A minFree of 0 (the check is off) never reports the target low, and a
// failing free-space call fails open, as the data directory monitor does.
func LowDiskCheck(dataLow func() bool, minFree uint64, free func(dir string) (uint64, error)) func(string) bool {
	return func(target string) bool {
		if dataLow != nil && dataLow() {
			return true
		}
		if minFree == 0 || free == nil {
			return false
		}
		n, err := free(target)
		return err == nil && n < minFree
	}
}
