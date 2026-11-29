// Package export builds a whole-account export: a ZIP with one mbox file per
// own mailbox, the contacts as vCard, one ICS file per own calendar and a JSON
// manifest.
//
// Export state is node-local. The archive lives at
// {data_dir}/exports/{user_id}/{export_id}.zip with a small JSON record beside
// it ({export_id}.json). Nothing is written through Raft and no Pebble key
// exists, so a node that did not build an export does not know it, and the
// limits (one build at a time per user, one a day, two builds per node) are
// per node as well. Ready exports survive a restart; a build that was running
// when the process stopped is marked failed at the next start.
package export

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	// Retention is how long a finished export stays downloadable.
	Retention = 24 * time.Hour
	// DailyWindow is the span in which one requester may start one export for
	// one account.
	DailyWindow = 24 * time.Hour
	// MaxConcurrentBuilds is the number of builds one node runs at once.
	MaxConcurrentBuilds = 2
	// SweepInterval is how often the sweep runs.
	SweepInterval = time.Hour

	// busyRetryAfter is the Retry-After for a refusal that has no known end.
	busyRetryAfter = 60 * time.Second

	recordVersion = 1

	// Statuses of a record.
	StatusBuilding = "building"
	StatusReady    = "ready"
	StatusFailed   = "failed"
)

// Errors Start and Open return. A LimitError wraps the limit errors.
var (
	ErrBusy     = errors.New("export: a build is already running for this account")
	ErrDaily    = errors.New("export: one export a day")
	ErrNodeBusy = errors.New("export: too many builds on this node")
	ErrLowDisk  = errors.New("export: low disk space")
	ErrNoUser   = errors.New("export: no such account")
	ErrInvalid  = errors.New("export: invalid identifier")
	ErrNotFound = errors.New("export: not found")
)

// LimitError is a refusal that clears after RetryAfter.
type LimitError struct {
	Err        error
	RetryAfter time.Duration
}

func (e *LimitError) Error() string { return e.Err.Error() }
func (e *LimitError) Unwrap() error { return e.Err }

var (
	userIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	exportIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// ValidUserID reports whether id is safe to use as a path segment.
func ValidUserID(id string) bool { return userIDPattern.MatchString(id) }

// ValidExportID reports whether id has the shape of an export id (32
// lowercase hex characters).
func ValidExportID(id string) bool { return exportIDPattern.MatchString(id) }

// Record is the small sidecar next to an archive.
type Record struct {
	Version     int       `json:"version"`
	ID          string    `json:"export_id"`
	UserID      string    `json:"user_id"`
	RequestedBy string    `json:"requested_by"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	FinishedAt  time.Time `json:"finished_at,omitzero"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	Size        int64     `json:"size,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
}

// Config is what a Manager needs. A nil store makes its part of the export
// empty rather than failing.
type Config struct {
	DataDir string
	Pebble  *store.PebbleStore

	Mailboxes *store.MailboxStore
	Contacts  *store.ContactStore
	Calendars *store.CalendarStore
	Events    *store.EventStore
	Tasks     *store.TaskStore
	Blobs     *store.BlobStore

	// WriteVCards writes the contacts as one vCard file.
	WriteVCards func(w io.Writer, contacts []*bongov1.Contact) error
	// CalendarICS renders one calendar's events and tasks as an iCalendar file.
	CalendarICS func(events []*bongov1.Event, tasks []*bongov1.Task) ([]byte, error)

	// LowDisk reports a nearly full disk. A build is refused while it is true,
	// and a running build checks it again as it goes (see diskCheckEvery) and
	// fails, removing its partial file.
	LowDisk func() bool
	// Context, when set, is the parent of every build's context, so the
	// owner's lifecycle cancels running builds. Close still has to be called:
	// it is what waits for them, and the stores they read must stay open
	// until it returns. nil means context.Background().
	Context context.Context
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

type running struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Manager starts, tracks and sweeps the exports of one node.
type Manager struct {
	cfg    Config
	logger *slog.Logger
	now    func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	running map[string]*running // by target user id
	// deleting counts the DeleteUser calls in progress per account. Start
	// refuses an account while it is non-zero, so a Start racing a deletion
	// cannot recreate the directory DeleteUser is removing.
	deleting map[string]int

	// beforeBuild, when set, runs at the start of a build goroutine. Tests use
	// it to hold a build open.
	beforeBuild func(ctx context.Context)
	// beforeStartLock runs in Start before m.mu is taken, and duringDelete in
	// DeleteUser between marking the account and removing its directory.
	// Tests use them to force a Start to overlap a deletion.
	beforeStartLock func()
	duringDelete    func()
}

// New creates a Manager and recovers the state a previous process left: a
// record still "building" becomes "failed" and its partial file is removed.
func New(cfg Config) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	parent := cfg.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	m := &Manager{
		cfg: cfg, logger: logger, now: cfg.Now,
		ctx: ctx, cancel: cancel,
		running:  make(map[string]*running),
		deleting: make(map[string]int),
	}
	m.recover()
	return m
}

// Close cancels running builds and waits for them. It is the point the owner
// must reach before closing the stores a build reads: cancelling
// Config.Context alone stops the builds but does not wait for them.
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

func (m *Manager) root() string { return filepath.Join(m.cfg.DataDir, "exports") }

// userDir is the directory of one account. The caller has validated userID.
func (m *Manager) userDir(userID string) string { return filepath.Join(m.root(), userID) }

func (m *Manager) zipPath(userID, id string) string {
	return filepath.Join(m.userDir(userID), id+".zip")
}
func (m *Manager) partPath(userID, id string) string {
	return filepath.Join(m.userDir(userID), id+".zip.part")
}
func (m *Manager) recordPath(userID, id string) string {
	return filepath.Join(m.userDir(userID), id+".json")
}

func newExportID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (m *Manager) readRecord(userID, id string) (*Record, error) {
	b, err := os.ReadFile(m.recordPath(userID, id)) // #nosec G304 -- both segments are validated ids
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("parsing export record: %w", err)
	}
	if rec.ID != id || rec.UserID != userID {
		return nil, errors.New("export record does not match its path")
	}
	return &rec, nil
}

func (m *Manager) writeRecord(rec *Record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := m.recordPath(rec.UserID, rec.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.recordPath(rec.UserID, rec.ID))
}

// records lists the readable records of one account, newest first.
func (m *Manager) records(userID string) []*Record {
	entries, err := os.ReadDir(m.userDir(userID))
	if err != nil {
		return nil
	}
	var out []*Record
	for _, e := range entries {
		name := e.Name()
		if len(name) != 32+len(".json") || filepath.Ext(name) != ".json" {
			continue
		}
		id := name[:32]
		if !ValidExportID(id) {
			continue
		}
		rec, err := m.readRecord(userID, id)
		if err != nil {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// recover runs once at start-up.
func (m *Manager) recover() {
	users, err := os.ReadDir(m.root())
	if err != nil {
		return
	}
	for _, u := range users {
		if !u.IsDir() || !ValidUserID(u.Name()) {
			continue
		}
		userID := u.Name()
		for _, rec := range m.records(userID) {
			if rec.Status != StatusBuilding {
				continue
			}
			_ = os.Remove(m.partPath(userID, rec.ID))
			rec.Status = StatusFailed
			rec.FinishedAt = m.now()
			if err := m.writeRecord(rec); err != nil {
				m.logger.Warn("export: marking an interrupted build failed", "user_id", userID, "export_id", rec.ID, "error", err)
			}
		}
	}
}

// Start begins an export of target's data requested by requester and returns
// its id. The build runs in the background under the Manager's own context,
// never the request's. Refusals are a *LimitError wrapping ErrBusy, ErrDaily
// or ErrNodeBusy, or ErrLowDisk, ErrNoUser and ErrInvalid.
func (m *Manager) Start(target, requester string) (string, error) {
	if !ValidUserID(target) || requester == "" || !ValidUserID(requester) {
		return "", ErrInvalid
	}
	if m.beforeStartLock != nil {
		m.beforeStartLock()
	}

	// The profile is read under m.mu, and a deletion in progress refuses the
	// account, so a Start cannot pass the check, lose the race to DeleteUser
	// and then create the directory DeleteUser has just removed.
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return "", errors.New("export: shutting down")
	}
	if m.deleting[target] > 0 {
		return "", ErrNoUser
	}
	if m.cfg.Pebble != nil {
		if _, err := store.LoadUserProfile(m.cfg.Pebble, target); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return "", ErrNoUser
			}
			return "", fmt.Errorf("export: reading profile: %w", err)
		}
	}
	if _, busy := m.running[target]; busy {
		return "", &LimitError{Err: ErrBusy, RetryAfter: busyRetryAfter}
	}
	now := m.now()
	var wait time.Duration
	for _, rec := range m.records(target) {
		if rec.RequestedBy != requester || rec.Status == StatusFailed {
			continue
		}
		if until := rec.CreatedAt.Add(DailyWindow).Sub(now); until > wait {
			wait = until
		}
	}
	if wait > 0 {
		return "", &LimitError{Err: ErrDaily, RetryAfter: wait}
	}
	if len(m.running) >= MaxConcurrentBuilds {
		return "", &LimitError{Err: ErrNodeBusy, RetryAfter: busyRetryAfter}
	}
	if m.cfg.LowDisk != nil && m.cfg.LowDisk() {
		return "", ErrLowDisk
	}

	id, err := newExportID()
	if err != nil {
		return "", fmt.Errorf("export: generating id: %w", err)
	}
	if err := os.MkdirAll(m.userDir(target), 0o700); err != nil {
		return "", fmt.Errorf("export: creating directory: %w", err)
	}
	rec := &Record{
		Version: recordVersion, ID: id, UserID: target, RequestedBy: requester,
		Status: StatusBuilding, CreatedAt: now,
	}
	if err := m.writeRecord(rec); err != nil {
		return "", fmt.Errorf("export: writing record: %w", err)
	}

	ctx, cancel := context.WithCancel(m.ctx)
	r := &running{cancel: cancel, done: make(chan struct{})}
	m.running[target] = r
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(r.done)
		defer func() {
			m.mu.Lock()
			delete(m.running, target)
			m.mu.Unlock()
			cancel()
		}()
		m.runBuild(ctx, rec)
	}()
	m.logger.Info("export: started", "user_id", target, "requested_by", requester, "export_id", id)
	return id, nil
}

// runBuild builds the archive and records the outcome. A failed or cancelled
// build removes its partial file.
func (m *Manager) runBuild(ctx context.Context, rec *Record) {
	if m.beforeBuild != nil {
		m.beforeBuild(ctx)
	}
	part := m.partPath(rec.UserID, rec.ID)
	size, sum, counts, err := m.build(ctx, rec, part)
	if m.profileGone(rec.UserID) {
		// The account was deleted while the build ran, on this node or (seen
		// through replication) on another. Leave nothing behind: no archive
		// and no record. A DeleteUser on this node removes the directory
		// after this build stops; the sweep covers the rest.
		_ = os.Remove(part)
		m.removeExport(rec.UserID, rec.ID)
		_ = os.Remove(m.userDir(rec.UserID)) // only when empty
		m.logger.Info("export: account deleted during the build; discarded", "user_id", rec.UserID, "export_id", rec.ID)
		return
	}
	if err == nil {
		err = os.Rename(part, m.zipPath(rec.UserID, rec.ID))
	}
	rec.FinishedAt = m.now()
	if err != nil {
		_ = os.Remove(part)
		rec.Status = StatusFailed
		m.logger.Warn("export: build failed", "user_id", rec.UserID, "requested_by", rec.RequestedBy, "export_id", rec.ID, "error", err)
	} else {
		rec.Status = StatusReady
		rec.ExpiresAt = rec.FinishedAt.Add(Retention)
		rec.Size, rec.SHA256 = size, sum
		m.logger.Info("export: ready", "user_id", rec.UserID, "requested_by", rec.RequestedBy, "export_id", rec.ID,
			"files", counts.files, "messages", counts.messages, "missing_blobs", counts.missing, "bytes", size)
	}
	if werr := m.writeRecord(rec); werr != nil {
		m.logger.Warn("export: writing the final record failed", "user_id", rec.UserID, "export_id", rec.ID, "error", werr)
	}
}

// List returns the records of target that requester started and that have not
// expired, newest first.
func (m *Manager) List(target, requester string) []Record {
	if !ValidUserID(target) {
		return nil
	}
	now := m.now()
	var out []Record
	for _, rec := range m.records(target) {
		if rec.RequestedBy != requester {
			continue
		}
		if rec.Status == StatusReady && !now.Before(rec.ExpiresAt) {
			continue
		}
		if rec.Status == StatusFailed && now.Sub(rec.FinishedAt) > Retention {
			continue
		}
		out = append(out, *rec)
	}
	return out
}

// Open returns the archive of export id of account target for requester. Every
// failure is ErrNotFound: an absent export, another account's, another
// requester's, one still building or failed, and an expired one are
// indistinguishable. The caller closes the file.
func (m *Manager) Open(target, id, requester string) (*os.File, *Record, error) {
	if !ValidUserID(target) || !ValidExportID(id) || requester == "" {
		return nil, nil, ErrNotFound
	}
	rec, err := m.readRecord(target, id)
	if err != nil {
		return nil, nil, ErrNotFound
	}
	if rec.UserID != target || rec.RequestedBy != requester || rec.Status != StatusReady || !m.now().Before(rec.ExpiresAt) {
		return nil, nil, ErrNotFound
	}
	f, err := os.Open(m.zipPath(target, id)) // #nosec G304 -- validated ids only
	if err != nil {
		return nil, nil, ErrNotFound
	}
	return f, rec, nil
}

// DeleteUser stops a running build of the account and removes its export
// directory. It is the cleanup on account deletion; a deletion on another node
// is caught by the sweep.
func (m *Manager) DeleteUser(userID string) error {
	if !ValidUserID(userID) {
		return ErrInvalid
	}
	m.mu.Lock()
	m.deleting[userID]++
	r := m.running[userID]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if m.deleting[userID]--; m.deleting[userID] <= 0 {
			delete(m.deleting, userID)
		}
		m.mu.Unlock()
	}()
	if r != nil {
		r.cancel()
		<-r.done
	}
	if m.duringDelete != nil {
		m.duringDelete()
	}
	if err := os.RemoveAll(m.userDir(userID)); err != nil {
		return fmt.Errorf("export: removing directory: %w", err)
	}
	return nil
}

// Sweep removes expired exports, partial files with no running build and the
// directory of an account whose profile no longer exists on this node.
func (m *Manager) Sweep() {
	users, err := os.ReadDir(m.root())
	if err != nil {
		return
	}
	now := m.now()
	for _, u := range users {
		if !u.IsDir() || !ValidUserID(u.Name()) {
			continue
		}
		userID := u.Name()
		if m.profileGone(userID) {
			if err := m.DeleteUser(userID); err != nil {
				m.logger.Warn("export: removing the files of a deleted account failed", "user_id", userID, "error", err)
			} else {
				m.logger.Info("export: removed the files of a deleted account", "user_id", userID)
			}
			continue
		}
		m.sweepUser(userID, now)
	}
}

func (m *Manager) profileGone(userID string) bool {
	if m.cfg.Pebble == nil {
		return false
	}
	_, err := store.LoadUserProfile(m.cfg.Pebble, userID)
	return errors.Is(err, store.ErrNotFound)
}

func (m *Manager) sweepUser(userID string, now time.Time) {
	m.mu.Lock()
	_, building := m.running[userID]
	m.mu.Unlock()

	entries, err := os.ReadDir(m.userDir(userID))
	if err != nil {
		return
	}
	known := map[string]bool{}
	for _, rec := range m.records(userID) {
		known[rec.ID] = true
		expired := false
		switch rec.Status {
		case StatusReady:
			expired = !now.Before(rec.ExpiresAt)
		case StatusFailed:
			expired = now.Sub(rec.FinishedAt) > Retention
		case StatusBuilding:
			// A record with no running build was left by a crash; recover marks
			// it at start, so only a running one is kept here.
			expired = !building
		}
		if expired {
			m.removeExport(userID, rec.ID)
		}
	}
	for _, e := range entries {
		name := e.Name()
		if len(name) < 32 || !ValidExportID(name[:32]) || known[name[:32]] || building {
			continue
		}
		// A file of no known export (a partial left by a failed removal, a
		// record that no longer parses) and no running build to own it.
		_ = os.Remove(filepath.Join(m.userDir(userID), name))
	}
	if left, err := os.ReadDir(m.userDir(userID)); err == nil && len(left) == 0 && !building {
		_ = os.Remove(m.userDir(userID))
	}
}

func (m *Manager) removeExport(userID, id string) {
	for _, p := range []string{m.zipPath(userID, id), m.partPath(userID, id), m.recordPath(userID, id), m.recordPath(userID, id) + ".tmp"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			m.logger.Warn("export: removing an expired file failed", "user_id", userID, "export_id", id, "error", err)
		}
	}
}

// Run sweeps at start and then every SweepInterval until ctx is done.
func (m *Manager) Run(ctx context.Context) {
	m.Sweep()
	t := time.NewTicker(SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Sweep()
		}
	}
}
