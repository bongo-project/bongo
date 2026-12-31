package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Reasons a restore is refused before anything is written. Each has fixed
// text: they reach the operator's terminal and the HTTP response.
var (
	ErrNotLeader       = errors.New("restore must run on the Raft leader")
	ErrOverQuota       = errors.New("restoring would exceed the account's quota; free space or pass --ignore-quota")
	ErrAccountNotFound = errors.New("the account does not exist on this server; create it with bongo user create first")
	ErrAmbiguousSource = errors.New("several accounts in the backup directory claim this address; pass --source-user")
	ErrInvalidRequest  = errors.New("invalid restore request")
	ErrMailboxNotFound = errors.New("the backup run has no such mailbox")
)

// Restore modes.
const (
	// ModeRestored writes the messages into a new folder tree called
	// "Restored {date}/{source folder}" and touches nothing else.
	ModeRestored = "restored"
	// ModeReplace makes each restored folder match the backup, after saving
	// the account as a new backup run.
	ModeReplace = "replace"
)

const (
	// MaxRestoreMessages bounds a --messages list.
	MaxRestoreMessages = 1000
	restoredLayout     = "2006-01-02 15:04:05"
	restoredPrefix     = "Restored "
)

// MailboxWriter is the part of the mailbox store a restore uses.
// *store.MailboxStore implements it.
type MailboxWriter interface {
	GetMailbox(userID, name string) (*bongov1.MailboxMeta, error)
	CreateMailbox(userID, name string) error
	ListMessages(userID, mailbox string) ([]*bongov1.MailboxMessage, error)
	DeliverMessage(userID, mailbox string, meta *bongov1.MailMeta, flags uint32) (uint32, error)
	ExpungeUIDs(userID, mailbox string, uids []uint32) error
}

// BlobPutter writes a blob through the blob store's normal path, which
// refreshes the mtime of an existing blob so the GC's grace window restarts.
// *store.BlobStore implements it.
type BlobPutter interface {
	PutReader(r io.Reader) (hash string, size int64, err error)
}

// QuotaChecker reports whether adding bytes would pass the account's quota.
// *store.DomainQuotaStore implements it.
type QuotaChecker interface {
	RecipientWouldExceedQuota(userID string, addBytes int64) (bool, error)
}

// TagStore is the part of the tag store a restore uses.
// *store.TagStore implements it.
type TagStore interface {
	GetTag(userID, name string) (*bongov1.TagMeta, error)
	CreateTag(userID, name string) (*bongov1.TagMeta, error)
	UpdateTagColour(userID, name string, colourIndex int32) (*bongov1.TagMeta, error)
}

// Restorer restores messages of a backup into a live account. It shares the
// Runner's one-at-a-time semaphore, so a restore and a backup never overlap
// on a node.
type Restorer struct {
	Runner     *Runner
	Mailboxes  MailboxWriter
	Blobs      BlobPutter
	Tags       TagStore
	Quota      QuotaChecker
	Namespaces store.IMAPNamespaces
	// Resolve finds the live account an address or user id names. It returns
	// ErrUserNotFound when there is none.
	Resolve func(who string) (userID, address string, err error)
	// IsLeader reports whether this node is the Raft leader. Nil means no.
	IsLeader func() bool
	// MaxBlobBytes bounds one blob read from the backup directory; zero
	// means MaxValueLen.
	MaxBlobBytes int64

	// afterDeliver, when set, runs after each delivered message with the
	// running count of deliveries; a test returns an error to interrupt.
	afterDeliver func(n int) error
	// beforeWrite, when set, runs once, after the safety backup and before
	// the first write.
	beforeWrite func()
}

// RestoreRequest is one restore.
type RestoreRequest struct {
	Dir     string `json:"dir"`
	Address string `json:"address"`
	// SourceUser names the account directory in the backup when several
	// claim the address.
	SourceUser string `json:"source_user,omitempty"`
	// At is a run stamp (TimestampLayout) or RFC 3339; empty means the
	// newest complete run.
	At string `json:"at,omitempty"`
	// Mailbox limits the restore to one source folder.
	Mailbox string `json:"mailbox,omitempty"`
	// Messages limits the restore to these source GUIDs, as backup search
	// prints them.
	Messages    []string `json:"messages,omitempty"`
	Mode        string   `json:"mode,omitempty"`
	IgnoreQuota bool     `json:"ignore_quota,omitempty"`
}

// MailboxResult is the outcome for one source folder.
type MailboxResult struct {
	Source             string `json:"source"`
	Target             string `json:"target"`
	Restored           int    `json:"restored"`
	AlreadyPresent     int    `json:"already_present"`
	SkippedNoBody      int    `json:"skipped_no_body"`
	SkippedCorrupt     int    `json:"skipped_corrupt"`
	SkippedInvalidName int    `json:"skipped_invalid_name"`
	Expunged           int    `json:"expunged"`
}

// RestoreResult reports how far a restore got.
type RestoreResult struct {
	Run          string          `json:"run"`
	Mode         string          `json:"mode"`
	SafetyBackup string          `json:"safety_backup,omitempty"`
	TagsCreated  int             `json:"tags_created"`
	Mailboxes    []MailboxResult `json:"mailboxes"`
	NotFound     []string        `json:"not_found,omitempty"`
	Complete     bool            `json:"complete"`
	ErrorClass   string          `json:"error_class,omitempty"`
}

// Skipped is the number of messages the restore could not restore.
func (r *RestoreResult) Skipped() int {
	n := 0
	for _, m := range r.Mailboxes {
		n += m.SkippedNoBody + m.SkippedCorrupt + m.SkippedInvalidName
	}
	return n
}

// RunInfo describes one complete-looking backup run, for --list.
type RunInfo struct {
	Run          string `json:"run"`
	UserID       string `json:"user_id"`
	Address      string `json:"address"`
	CreatedAt    string `json:"created_at"`
	KeyCount     int    `json:"key_count"`
	BlobCount    int    `json:"blob_count"`
	BlobsMissing int    `json:"blobs_missing"`
	BlobsCorrupt int    `json:"blobs_corrupt"`
	// Partial is true when the run lacks blobs: its messages without a body
	// cannot be restored.
	Partial bool `json:"partial"`
}

// runStamp is the TimestampLayout stamp a manifest's run carries in its file
// names.
func runStamp(m *Manifest) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
	if err != nil {
		return "", fmt.Errorf("manifest created_at: %w", ErrCorrupt)
	}
	return t.UTC().Format(TimestampLayout), nil
}

// DerivedGUID is the mail GUID a restored copy of sourceGUID gets in the
// target account for one run. It depends on all three, so a rerun finds its
// own earlier copies and two runs never share one.
func DerivedGUID(targetUserID, runStamp, sourceGUID string) string {
	sum := sha256.Sum256([]byte("bongo-restore\x00" + targetUserID + "\x00" + runStamp + "\x00" + sourceGUID))
	return hex.EncodeToString(sum[:])[:32]
}

// RestoredName is the folder a restored-mode copy of a source folder goes to.
func RestoredName(m *Manifest, source string) (string, error) {
	t, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
	if err != nil {
		return "", fmt.Errorf("manifest created_at: %w", ErrCorrupt)
	}
	return restoredPrefix + t.UTC().Format(restoredLayout) + "/" + source, nil
}

// validGUID reports whether s has the shape of a mail GUID one of the
// server's writers produces. The list is closed on purpose: a GUID becomes a
// path element of a Pebble key, and the key file and --messages are input.
//
//   - 32 lower-case hex: restore's DerivedGUID and cross-owner COPY/MOVE
//     (store.ValidMailboxID).
//   - a lower-case canonical UUID (8-4-4-4-12): pipeline delivery, journal
//     reports and web compose Sent copies (uuid.String, uuid.NewSHA1).
//   - {unix nanos}-{8 lower hex}: IMAP APPEND (and older web drafts).
//   - draft-, import- or welcome- followed by {unix nanos}-{8 lower hex}:
//     web drafts, the web mbox import and the admin welcome message.
//
// A message whose GUID has any other shape is not restored (its folder entry
// is ignored when the key file is read), and --messages refuses it.
func validGUID(s string) bool {
	switch {
	case store.ValidMailboxID(s):
		return true
	case isLowerUUID(s):
		return true
	}
	for _, p := range []string{"draft-", "import-", "welcome-"} {
		if rest, ok := strings.CutPrefix(s, p); ok {
			return isStampHash(rest)
		}
	}
	return isStampHash(s)
}

// isLowerUUID reports whether s is a UUID in canonical lower-case form.
func isLowerUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isLowerHex(c) {
				return false
			}
		}
	}
	return true
}

// isStampHash reports whether s is {decimal unix nanos}-{8 lower hex}: 1 to
// 19 digits (an int64), a hyphen and the first 8 characters of a blob hash.
func isStampHash(s string) bool {
	stamp, hash, ok := strings.Cut(s, "-")
	if !ok || len(stamp) == 0 || len(stamp) > 19 || !allDigits(stamp) || len(hash) != 8 {
		return false
	}
	for i := range len(hash) {
		if !isLowerHex(hash[i]) {
			return false
		}
	}
	return true
}

func isLowerHex(c byte) bool { return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') }

// ParseMessages splits a comma-separated GUID list, as the CLI sends it,
// checking each GUID and the count.
func ParseMessages(list string) ([]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, g := range strings.Split(list, ",") {
		g = strings.TrimSpace(g)
		if !validGUID(g) {
			return nil, fmt.Errorf("%w: a message id is malformed", ErrInvalidRequest)
		}
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	if len(out) > MaxRestoreMessages {
		return nil, fmt.Errorf("%w: more than %d messages", ErrInvalidRequest, MaxRestoreMessages)
	}
	return out, nil
}

// parseAt reads --at: a run stamp or RFC 3339. The zero time means latest.
func parseAt(at string) (time.Time, error) {
	if at == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(TimestampLayout, at); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%w: --at is neither a run stamp nor RFC 3339", ErrInvalidRequest)
}

// matchUsers finds the account directories in the tree whose manifests name
// who (an address or user id), reading manifests only. sourceUser, when set,
// restricts the answer to that directory.
func matchUsers(t *tree, whos []string, sourceUser string) ([]string, error) {
	d, err := t.root.Open(usersDir)
	if err != nil {
		return nil, err
	}
	ids, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, err
	}
	sort.Strings(ids)
	var found []string
	for _, id := range ids {
		if !safeID(id) || (sourceUser != "" && id != sourceUser) {
			continue
		}
		ms, _, err := listBackups(t, id)
		if err != nil {
			continue
		}
	manifests:
		for _, m := range ms {
			for _, w := range whos {
				if w != "" && (strings.EqualFold(m.UserID, w) || strings.EqualFold(m.Address, w)) {
					found = append(found, id)
					break manifests
				}
			}
		}
	}
	return found, nil
}

// ListRuns lists the runs in dir that name who, newest first. It writes
// nothing and does not need the account to exist.
func ListRuns(dir, who, sourceUser string, forbidden ...string) ([]RunInfo, error) {
	v, err := validateDir(dir, false, forbidden...)
	if err != nil {
		return nil, err
	}
	t, err := openTree(v, false)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	whos := []string{strings.ToLower(strings.TrimSpace(who))}
	users, err := matchUsers(t, whos, sourceUser)
	if err != nil {
		return nil, err
	}
	switch len(users) {
	case 0:
		return nil, ErrNoBackup
	case 1:
	default:
		return nil, ErrAmbiguousSource
	}
	ms, _, err := listBackups(t, users[0])
	if err != nil {
		return nil, err
	}
	var out []RunInfo
	for _, m := range ms {
		stamp, err := runStamp(&m)
		if err != nil {
			continue
		}
		out = append(out, RunInfo{Run: stamp, UserID: m.UserID, Address: m.Address, CreatedAt: m.CreatedAt,
			KeyCount: m.KeyCount, BlobCount: m.BlobCount, BlobsMissing: m.BlobsMissing, BlobsCorrupt: m.BlobsCorrupt,
			Partial: m.BlobsMissing > 0 || m.BlobsCorrupt > 0})
	}
	return out, nil
}

// verifyKeyFile hashes a run's key file and compares it with its manifest.
func verifyKeyFile(t *tree, m *Manifest) error {
	f, err := t.root.Open(usersDir + "/" + m.UserID + "/" + m.KeyFile)
	if err != nil {
		return fmt.Errorf("opening key file: %w", errors.Join(ErrNoBackup, err))
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return fmt.Errorf("reading key file: %w", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != m.KeyFileSHA256 {
		return fmt.Errorf("key file digest does not match its manifest: %w", ErrCorrupt)
	}
	return nil
}

// chooseRun picks the newest complete run of userID at or before at (any when
// at is zero): its manifest is present and its key file matches the digest.
func chooseRun(t *tree, userID string, at time.Time) (*Manifest, error) {
	ms, _, err := listBackups(t, userID)
	if err != nil {
		return nil, err
	}
	corrupt := false
	for i := range ms {
		m := ms[i]
		created, err := time.Parse(time.RFC3339Nano, m.CreatedAt)
		if err != nil {
			continue
		}
		if !at.IsZero() && created.After(at) {
			continue
		}
		if err := verifyKeyFile(t, &m); err != nil {
			if errors.Is(err, ErrCorrupt) {
				corrupt = true
				continue
			}
			if errors.Is(err, ErrNoBackup) {
				continue
			}
			return nil, err
		}
		return &m, nil
	}
	if corrupt {
		return nil, fmt.Errorf("no run passes its key file check: %w", ErrCorrupt)
	}
	return nil, ErrNoBackup
}

// runData is what a restore reads from a key file: the account's folders and
// messages, the MailMeta records (raw, decoded only when used) and its tag
// definitions. Nothing is acted on until the whole file has passed its
// digest.
type runData struct {
	boxes map[string]*boxData
	mail  map[string][]byte
	tags  []*bongov1.TagMeta
}

type boxData struct {
	msgs []*bongov1.MailboxMessage
}

// maxRestoreMailBytes bounds the MailMeta records held in memory for one
// restore; a run over it is refused rather than loaded.
const maxRestoreMailBytes = 1 << 30

// ErrRunTooLarge means a backup run holds more mail records than a restore
// loads at once.
var ErrRunTooLarge = errors.New("backup run too large to restore")

func loadRunData(t *tree, m *Manifest) (*runData, error) {
	var mailBytes int
	var tooLarge bool
	rd := &runData{boxes: map[string]*boxData{}, mail: map[string][]byte{}}
	prefix := "/user/" + m.UserID + "/"
	keyPath := usersDir + "/" + m.UserID + "/" + m.KeyFile
	err := readKeyFile(t, keyPath, m.KeyFileSHA256, func(k, v []byte) {
		rest, ok := strings.CutPrefix(string(k), prefix)
		if !ok {
			return
		}
		switch {
		case strings.HasPrefix(rest, "mailbox/"):
			rest = rest[len("mailbox/"):]
			if i := strings.LastIndex(rest, "/msg/"); i > 0 && allDigits(rest[i+len("/msg/"):]) {
				var mm bongov1.MailboxMessage
				// A GUID of a shape the server does not write is kept here and
				// counted corrupt when planned: it must still be in the keep
				// set, or replace mode would expunge the live original.
				if proto.Unmarshal(v, &mm) != nil || mm.MailGuid == "" {
					return
				}
				name := rest[:i]
				b := rd.boxes[name]
				if b == nil {
					b = &boxData{}
					rd.boxes[name] = b
				}
				b.msgs = append(b.msgs, &mm)
				return
			}
			if name, ok := strings.CutSuffix(rest, "/meta"); ok && name != "" {
				if rd.boxes[name] == nil {
					rd.boxes[name] = &boxData{}
				}
			}
		case strings.HasPrefix(rest, "mail/"):
			guid := rest[len("mail/"):]
			if mailBytes += len(v); mailBytes > maxRestoreMailBytes {
				tooLarge = true
				return
			}
			if validGUID(guid) && !tooLarge {
				rd.mail[guid] = append([]byte(nil), v...)
			}
		case strings.HasPrefix(rest, "tag/"):
			var tm bongov1.TagMeta
			if proto.Unmarshal(v, &tm) == nil && tm.Name == rest[len("tag/"):] {
				rd.tags = append(rd.tags, &tm)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if tooLarge {
		return nil, ErrRunTooLarge
	}
	for _, b := range rd.boxes {
		sort.Slice(b.msgs, func(i, j int) bool { return b.msgs[i].Uid < b.msgs[j].Uid })
	}
	sort.Slice(rd.tags, func(i, j int) bool {
		if rd.tags[i].SortOrder != rd.tags[j].SortOrder {
			return rd.tags[i].SortOrder < rd.tags[j].SortOrder
		}
		return rd.tags[i].Name < rd.tags[j].Name
	})
	return rd, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// blobOutcomeRestore is what reading one blob from the backup directory
// found.
type blobRead int

const (
	blobOK blobRead = iota
	blobAbsent
	blobBad
)

// readBlobInto reads the blob a hash names from the backup tree and puts it
// into the blob store. The file is a regular file within the size bound whose
// SHA-256 is its name; it is hashed once before the store sees any of it, so
// bytes that do not match never reach the store, and the store's own hash is
// compared again after the write (the file could change in between).
func (rs *Restorer) readBlobInto(t *tree, hash string) (blobRead, int64, error) {
	if !store.IsValidHash(hash) {
		return blobBad, 0, nil
	}
	limit := rs.MaxBlobBytes
	if limit <= 0 {
		limit = MaxValueLen
	}
	name := BlobPath(hash)
	li, err := t.root.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return blobAbsent, 0, nil
		}
		return blobBad, 0, fmt.Errorf("checking blob: %w", err)
	}
	if !li.Mode().IsRegular() || li.Size() > limit {
		return blobBad, 0, nil
	}
	open := func() (*os.File, error) {
		f, err := t.root.Open(name)
		if err != nil {
			return nil, err
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
			_ = f.Close()
			return nil, errBlobSwapped
		}
		return f, nil
	}

	f, err := open()
	if err != nil {
		if errors.Is(err, errBlobSwapped) {
			return blobBad, 0, nil
		}
		return blobBad, 0, fmt.Errorf("opening blob: %w", err)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	_ = f.Close()
	if err != nil {
		return blobBad, 0, fmt.Errorf("reading blob: %w", err)
	}
	if n > limit || hex.EncodeToString(h.Sum(nil)) != hash {
		return blobBad, 0, nil
	}

	f, err = open()
	if err != nil {
		if errors.Is(err, errBlobSwapped) {
			return blobBad, 0, nil
		}
		return blobBad, 0, fmt.Errorf("opening blob: %w", err)
	}
	defer f.Close()
	got, _, err := rs.Blobs.PutReader(io.LimitReader(f, limit+1))
	if err != nil {
		return blobBad, 0, fmt.Errorf("storing blob: %w", err)
	}
	// A file that changed between the two reads lands in the store under its
	// real hash, unreferenced; the GC removes it after its grace period.
	if got != hash {
		return blobBad, 0, nil
	}
	return blobOK, n, nil
}

var errBlobSwapped = errors.New("blob file changed while it was read")

// planMsg is one message to restore into one folder.
type planMsg struct {
	srcGUID string
	mm      *bongov1.MailboxMessage
	derived string
}

// planBox is one source folder's part of a restore.
type planBox struct {
	source string
	target string
	// nameErr is set when the target name is refused; every message is
	// counted skipped_invalid_name.
	nameErr  bool
	msgs     []planMsg
	existing map[string]uint32 // mail guid -> uid in the live target folder
	liveUIDs map[uint32]string // uid -> mail guid, as listed before any write
	exists   bool
	// keep is every guid that may stay in a replaced folder: the source
	// GUIDs of the whole backed-up folder and the derived GUIDs.
	keep map[string]struct{}
	res  MailboxResult
}

// Restore restores from a backup run into an existing account. See
// docs/backup.md for the modes and the partial-failure rules.
//
// The returned result is non-nil once the restore got past its checks (so
// nothing was written before that); on a later error it reports how far it
// got and Complete is false.
func (rs *Restorer) Restore(ctx context.Context, req RestoreRequest) (*RestoreResult, error) {
	if req.Mode == "" {
		req.Mode = ModeRestored
	}
	if req.Mode != ModeRestored && req.Mode != ModeReplace {
		return nil, fmt.Errorf("%w: mode must be restored or replace", ErrInvalidRequest)
	}
	if len(req.Messages) > MaxRestoreMessages {
		return nil, fmt.Errorf("%w: more than %d messages", ErrInvalidRequest, MaxRestoreMessages)
	}
	for _, g := range req.Messages {
		if !validGUID(g) {
			return nil, fmt.Errorf("%w: a message id is malformed", ErrInvalidRequest)
		}
	}
	if strings.TrimSpace(req.Address) == "" || req.Dir == "" {
		return nil, fmt.Errorf("%w: address and dir are required", ErrInvalidRequest)
	}
	if req.SourceUser != "" && !safeID(req.SourceUser) {
		return nil, fmt.Errorf("%w: source user is malformed", ErrInvalidRequest)
	}
	at, err := parseAt(req.At)
	if err != nil {
		return nil, err
	}
	if rs.IsLeader == nil || !rs.IsLeader() {
		return nil, ErrNotLeader
	}
	if rs.Resolve == nil || rs.Mailboxes == nil || rs.Blobs == nil || rs.Tags == nil || rs.Quota == nil {
		return nil, errors.New("restore is not wired")
	}

	r := rs.Runner
	if !r.tryAcquire() {
		return nil, ErrBusy
	}
	defer func() { <-r.sem }()
	started := r.clock()

	replace := req.Mode == ModeReplace
	v, err := validateDir(req.Dir, replace, r.Forbidden...)
	if err != nil {
		return nil, err
	}
	low := func() bool { return r.LowDisk != nil && r.LowDisk(v.path) }
	if low() {
		return nil, ErrLowDisk
	}
	t, err := openTree(v, replace)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	unlock, err := t.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	targetID, targetAddr, err := rs.Resolve(req.Address)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, ErrAccountNotFound
		}
		return nil, fmt.Errorf("resolving account: %w", err)
	}
	if !safeID(targetID) {
		return nil, ErrAccountNotFound
	}

	users, err := matchUsers(t, []string{strings.ToLower(strings.TrimSpace(req.Address)), strings.ToLower(targetAddr), targetID}, req.SourceUser)
	if err != nil {
		return nil, fmt.Errorf("listing backup: %w", err)
	}
	switch len(users) {
	case 0:
		return nil, ErrNoBackup
	case 1:
	default:
		return nil, ErrAmbiguousSource
	}
	m, err := chooseRun(t, users[0], at)
	if err != nil {
		return nil, err
	}
	stamp, err := runStamp(m)
	if err != nil {
		return nil, err
	}
	rd, err := loadRunData(t, m)
	if err != nil {
		return nil, err
	}

	// Which folders and messages.
	wholeAccount := req.Mailbox == "" && len(req.Messages) == 0
	var names []string
	for n := range rd.boxes {
		if req.Mailbox == "" || n == req.Mailbox {
			names = append(names, n)
		}
	}
	if req.Mailbox != "" && len(names) == 0 {
		return nil, ErrMailboxNotFound
	}
	sort.Strings(names)
	want := map[string]bool{}
	for _, g := range req.Messages {
		want[g] = true
	}
	found := map[string]bool{}

	res := &RestoreResult{Run: stamp, Mode: req.Mode, Mailboxes: []MailboxResult{}}
	var plan []*planBox
	for _, name := range names {
		b := &planBox{source: name, keep: map[string]struct{}{}, existing: map[string]uint32{}, liveUIDs: map[uint32]string{}}
		badGUID := 0
		for _, mm := range rd.boxes[name].msgs {
			b.keep[mm.MailGuid] = struct{}{}
			if len(want) > 0 {
				if !want[mm.MailGuid] {
					continue
				}
				found[mm.MailGuid] = true
			}
			if !validGUID(mm.MailGuid) {
				badGUID++
				continue
			}
			d := DerivedGUID(targetID, stamp, mm.MailGuid)
			b.keep[d] = struct{}{}
			b.msgs = append(b.msgs, planMsg{srcGUID: mm.MailGuid, mm: mm, derived: d})
		}
		if len(want) > 0 && len(b.msgs) == 0 {
			continue
		}
		b.target, b.nameErr = rs.targetName(targetID, m, name, replace)
		b.res = MailboxResult{Source: name, Target: b.target, SkippedCorrupt: badGUID}
		if b.nameErr {
			b.res.SkippedInvalidName = len(b.msgs)
		} else if err := rs.loadExisting(targetID, b); err != nil {
			return nil, err
		}
		plan = append(plan, b)
	}
	for g := range want {
		if !found[g] {
			res.NotFound = append(res.NotFound, g)
		}
	}
	sort.Strings(res.NotFound)
	if len(want) > 0 && len(plan) == 0 && len(res.NotFound) == len(want) {
		return nil, fmt.Errorf("%w: none of the messages is in the run", ErrNoBackup)
	}

	// Quota, before anything is written: the size of the blobs of the
	// messages that are not in the target yet.
	var need int64
	for _, b := range plan {
		if b.nameErr {
			continue
		}
		for _, pm := range b.msgs {
			if rs.present(b, pm, replace) {
				continue
			}
			need += rs.blobBytes(t, rd, pm.srcGUID)
		}
	}
	if need > 0 {
		exceeded, err := rs.Quota.RecipientWouldExceedQuota(targetID, need)
		switch {
		case err != nil:
			return nil, fmt.Errorf("checking quota: %w", err)
		case exceeded && !req.IgnoreQuota:
			return nil, ErrOverQuota
		case exceeded:
			r.Logger.Warn("backup: restore passes the quota on operator request", "user_id", targetID, "bytes", need)
		}
	}

	if replace {
		// The account as it is now becomes a backup run before anything
		// changes, so a rollback can itself be undone. The run holds the
		// semaphore and the directory lock already.
		sm, err := r.runLocked(ctx, t, targetID, r.clock(), low)
		if err != nil {
			return nil, fmt.Errorf("saving the current account before the rollback: %w", err)
		}
		sstamp, err := runStamp(sm)
		if err != nil {
			return nil, err
		}
		res.SafetyBackup = sstamp
	}
	if rs.beforeWrite != nil {
		rs.beforeWrite()
	}

	logger := r.Logger
	fail := func(err error) (*RestoreResult, error) {
		res.Complete = false
		logger.Error("backup: restore stopped", "user_id", targetID, "restored", totalRestored(plan), "error_class", ErrorClass(err))
		for _, b := range plan {
			res.Mailboxes = append(res.Mailboxes, b.res)
		}
		return res, err
	}

	if wholeAccount {
		created, err := rs.restoreTags(targetID, rd)
		res.TagsCreated = created
		if err != nil {
			return fail(err)
		}
	}
	tagLive := map[string]bool{}
	liveTag := func(name string) bool {
		if v, ok := tagLive[name]; ok {
			return v
		}
		_, err := rs.Tags.GetTag(targetID, name)
		tagLive[name] = err == nil
		return err == nil
	}

	delivered := 0
	deliveredBlobs := map[string]int64{}
	for _, b := range plan {
		if b.nameErr {
			continue
		}
		if err := rs.ensureTarget(targetID, b, replace); err != nil {
			return fail(err)
		}
		for _, pm := range b.msgs {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			if low() {
				return fail(ErrLowDisk)
			}
			if rs.present(b, pm, replace) {
				b.res.AlreadyPresent++
				continue
			}
			metaRaw, ok := rd.mail[pm.srcGUID]
			if !ok {
				b.res.SkippedNoBody++
				continue
			}
			var meta bongov1.MailMeta
			if proto.Unmarshal(metaRaw, &meta) != nil || meta.RawMessage.GetHash() == "" {
				b.res.SkippedNoBody++
				continue
			}
			outcome, sizes, err := rs.putBlobs(t, &meta, deliveredBlobs)
			if err != nil {
				return fail(err)
			}
			switch outcome {
			case blobAbsent:
				b.res.SkippedNoBody++
				continue
			case blobBad:
				b.res.SkippedCorrupt++
				continue
			}
			// The key file is untrusted: sizes and layout are rebuilt from
			// what was verified, or the message is refused.
			if !rs.sealMeta(&meta, sizes) {
				b.res.SkippedCorrupt++
				continue
			}
			meta.Guid = pm.derived
			meta.Tags = restoredTags(meta.Tags, liveTag)
			flags := pm.mm.Flags &^ (store.FlagDeleted | store.FlagRecent)
			if _, err := rs.Mailboxes.DeliverMessage(targetID, b.target, &meta, flags); err != nil {
				return fail(fmt.Errorf("delivering restored message: %w", err))
			}
			// Only now, with a MailMeta referencing them, are the blobs safe
			// from the GC without another put.
			maps.Copy(deliveredBlobs, sizes)
			b.existing[pm.derived] = 0
			b.res.Restored++
			delivered++
			if rs.afterDeliver != nil {
				if err := rs.afterDeliver(delivered); err != nil {
					return fail(err)
				}
			}
		}
	}

	// Replace only removes once every copy is in place, and only what the
	// folder held before the first write (mail that arrived meanwhile stays),
	// by explicit UID: a message the user flagged \Deleted and left is never
	// swept up.
	if replace && len(req.Messages) == 0 {
		for _, b := range plan {
			if b.nameErr || !b.exists {
				continue
			}
			var gone []uint32
			for uid, guid := range b.liveUIDs {
				if _, ok := b.keep[guid]; !ok {
					gone = append(gone, uid)
				}
			}
			sort.Slice(gone, func(i, j int) bool { return gone[i] < gone[j] })
			for len(gone) > 0 {
				n := min(len(gone), store.MaxExpungeUIDs)
				if err := rs.Mailboxes.ExpungeUIDs(targetID, b.target, gone[:n]); err != nil {
					return fail(err)
				}
				b.res.Expunged += n
				gone = gone[n:]
			}
		}
	}

	for _, b := range plan {
		res.Mailboxes = append(res.Mailboxes, b.res)
	}
	res.Complete = true
	logger.Info("backup: restore finished", "user_id", targetID, "mode", req.Mode, "mailboxes", len(plan),
		"restored", totalRestored(plan), "already_present", totalOf(plan, func(r MailboxResult) int { return r.AlreadyPresent }),
		"skipped", res.Skipped(), "expunged", totalOf(plan, func(r MailboxResult) int { return r.Expunged }),
		"duration", r.clock().Sub(started).String())
	return res, nil
}

func totalRestored(plan []*planBox) int {
	return totalOf(plan, func(r MailboxResult) int { return r.Restored })
}

func totalOf(plan []*planBox, f func(MailboxResult) int) int {
	n := 0
	for _, b := range plan {
		n += f(b.res)
	}
	return n
}

// restoredTags is the tag list a restored message keeps. The key file is
// untrusted, so the list is rebuilt: names that are not a defined tag of the
// account are dropped, duplicates are dropped, and at most
// store.MaxTagsPerMessage are kept, in their stored order. A record with more
// is not something the server writes; its message is still restored (losing
// tags is better than losing the message) and the extra tags are dropped.
func restoredTags(in []string, live func(string) bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, tg := range in {
		if len(out) == store.MaxTagsPerMessage {
			break
		}
		if seen[tg] || store.ValidateTagName(tg) != nil || !live(tg) {
			continue
		}
		seen[tg] = true
		out = append(out, tg)
	}
	return out
}

// targetName is the folder a source folder is restored into, and whether it
// is refused.
func (rs *Restorer) targetName(userID string, m *Manifest, source string, replace bool) (string, bool) {
	name := source
	if !replace {
		n, err := RestoredName(m, source)
		if err != nil {
			return source, true
		}
		name = n
	}
	if err := store.ValidateMailboxName(rs.Namespaces, name); err != nil {
		// A folder that exists already is allowed to be replaced even when
		// today's rules would refuse its name.
		if replace {
			if _, gerr := rs.Mailboxes.GetMailbox(userID, name); gerr == nil {
				return name, false
			}
		}
		return name, true
	}
	return name, false
}

// loadExisting reads the live target folder, if there is one.
func (rs *Restorer) loadExisting(userID string, b *planBox) error {
	_, err := rs.Mailboxes.GetMailbox(userID, b.target)
	switch {
	case err == nil:
		b.exists = true
	case errors.Is(err, store.ErrNotFound):
		return nil
	default:
		return fmt.Errorf("reading mailbox: %w", err)
	}
	msgs, err := rs.Mailboxes.ListMessages(userID, b.target)
	if err != nil {
		return fmt.Errorf("listing mailbox: %w", err)
	}
	for _, mm := range msgs {
		b.existing[mm.MailGuid] = mm.Uid
		b.liveUIDs[mm.Uid] = mm.MailGuid
	}
	return nil
}

// present reports whether the message is in the target folder already: its
// derived copy (any mode), or in replace mode the original itself.
func (rs *Restorer) present(b *planBox, pm planMsg, replace bool) bool {
	if _, ok := b.existing[pm.derived]; ok {
		return true
	}
	if replace {
		if _, ok := b.existing[pm.srcGUID]; ok {
			return true
		}
	}
	return false
}

// ensureTarget creates the target folder (and the "Restored ..." parent) when
// it is missing. A folder is always created here, never left to
// DeliverMessage: that would give it UIDVALIDITY 1, and a re-created name
// would then reuse UIDs under the same validity.
func (rs *Restorer) ensureTarget(userID string, b *planBox, replace bool) error {
	if !replace {
		parent, _, _ := strings.Cut(b.target, "/")
		if err := rs.createIfMissing(userID, parent); err != nil {
			return err
		}
	}
	if err := rs.createIfMissing(userID, b.target); err != nil {
		return err
	}
	b.exists = true
	return nil
}

func (rs *Restorer) createIfMissing(userID, name string) error {
	_, err := rs.Mailboxes.GetMailbox(userID, name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("reading mailbox: %w", err)
	}
	if err := rs.Mailboxes.CreateMailbox(userID, name); err != nil {
		// CreateMailbox reports "already exists" as plain text; a second
		// look tells a lost race from a failure.
		if _, gerr := rs.Mailboxes.GetMailbox(userID, name); gerr == nil {
			return nil
		}
		return fmt.Errorf("creating mailbox: %w", err)
	}
	return nil
}

// putBlobs writes every blob a message references into the blob store, so a
// message is delivered only with all of its blobs verified and present. It
// returns the verified size of each of the message's blobs.
//
// delivered holds the blobs of messages already delivered in this run: those
// are referenced by a MailMeta, so the GC keeps them and they are not put
// again. A blob put for a message that was then skipped (another of its blobs
// missing or bad) is NOT in delivered: it is unreferenced, its grace window
// runs from that put, and a later message that uses it puts it again so the
// window restarts before the delivery references it.
func (rs *Restorer) putBlobs(t *tree, meta *bongov1.MailMeta, delivered map[string]int64) (blobRead, map[string]int64, error) {
	sizes := map[string]int64{}
	for _, h := range store.MailMetaBlobHashes(meta) {
		if _, ok := sizes[h]; ok {
			continue
		}
		if n, ok := delivered[h]; ok {
			sizes[h] = n
			continue
		}
		out, n, err := rs.readBlobInto(t, h)
		if err != nil {
			return blobBad, nil, err
		}
		if out != blobOK {
			return out, nil, nil
		}
		sizes[h] = n
	}
	return blobOK, sizes, nil
}

// maxLayoutSegments bounds the layout of one restored message.
const maxLayoutSegments = 10000

// sealMeta makes a MailMeta from the backup safe to deliver. sizes holds the
// verified byte count of every blob the message references. It overwrites
// each BlobRef size with the verified count (quota, IMAP QUOTA and the index
// all read it) and checks the layout against those blobs: literal lengths are
// non-negative and sum to exactly the skeleton, attachment indexes are in
// range and have a verified blob, and the rebuilt message is within the blob
// bound. It returns false
// for a record that fails, which the caller counts as corrupt.
//
// The authentication verdicts and spam score of the record (dkim_result,
// spf_result, spam_score and the like) are kept as they were when the message
// first arrived; a backup directory that can be written to can forge them,
// which docs/backup.md states.
func (rs *Restorer) sealMeta(meta *bongov1.MailMeta, sizes map[string]int64) bool {
	limit := rs.MaxBlobBytes
	if limit <= 0 {
		limit = MaxValueLen
	}
	skel, ok := sizes[meta.GetRawMessage().GetHash()]
	if !ok {
		return false
	}
	meta.RawMessage.Size = skel
	attSizes := make([]int64, len(meta.Attachments))
	for i, att := range meta.Attachments {
		if att.GetHash() == "" {
			// Delivery lists the attachments of a message it keeps whole
			// without a blob of their own. The size is only shown, and no
			// layout may use the attachment; keep it within the message.
			att.Size = min(max(att.Size, 0), skel)
			attSizes[i] = -1
			continue
		}
		n, ok := sizes[att.GetHash()]
		if !ok {
			return false
		}
		att.Size = n
		attSizes[i] = n
	}
	if len(meta.Layout) == 0 {
		// An unsplit record is the whole message in one blob. It lists its
		// attachments all the same: without a hash from delivery, with one
		// from IMAP APPEND.
		return true
	}
	if len(meta.Layout) > maxLayoutSegments {
		return false
	}
	var off, total int64
	for _, seg := range meta.Layout {
		switch seg.Kind {
		case bongov1.MessageSegment_LITERAL:
			n := seg.Length
			if n < 0 || n > skel-off {
				return false
			}
			off += n
			total += n
		case bongov1.MessageSegment_ATTACHMENT:
			idx := int(seg.AttachmentIndex)
			if idx < 0 || idx >= len(attSizes) || attSizes[idx] < 0 {
				return false
			}
			if attSizes[idx] > limit-total {
				return false
			}
			total += attSizes[idx]
		default:
			return false
		}
		if total > limit {
			return false
		}
	}
	return off == skel
}

// blobBytes is the size of the blobs of one message in the backup tree, a
// cheap estimate for the quota check (a missing or odd file counts 0).
func (rs *Restorer) blobBytes(t *tree, rd *runData, guid string) int64 {
	var meta bongov1.MailMeta
	if proto.Unmarshal(rd.mail[guid], &meta) != nil {
		return 0
	}
	var n int64
	for _, h := range store.MailMetaBlobHashes(&meta) {
		if !store.IsValidHash(h) {
			continue
		}
		if fi, err := t.root.Lstat(BlobPath(h)); err == nil && fi.Mode().IsRegular() {
			n += fi.Size()
		}
	}
	return n
}

// restoreTags creates the run's tag definitions that the account lacks, so
// restored tags keep their definition. An existing tag is left alone, also
// one created concurrently (store.ErrTagExists). A definition over the
// per-user cap (store.ErrTagLimit) is not created: messages tagged with it
// lose the tag, and the count is logged at WARN with the user id (never a tag
// name). Any other failure of CreateTag or UpdateTagColour, a Raft write
// among them, stops the restore before any message is written.
func (rs *Restorer) restoreTags(userID string, rd *runData) (int, error) {
	created, capped := 0, 0
	defer func() {
		if capped > 0 {
			rs.Runner.Logger.Warn("backup: restore skipped tag definitions over the per-user cap",
				"user_id", userID, "count", capped)
		}
	}()
	for _, tm := range rd.tags {
		if store.ValidateTagName(tm.Name) != nil {
			continue
		}
		if _, err := rs.Tags.GetTag(userID, tm.Name); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return created, fmt.Errorf("reading tag: %w", err)
		}
		if _, err := rs.Tags.CreateTag(userID, tm.Name); err != nil {
			switch {
			case errors.Is(err, store.ErrTagExists):
				continue
			case errors.Is(err, store.ErrTagLimit):
				capped++
				continue
			}
			return created, fmt.Errorf("creating tag: %w", err)
		}
		created++
		if tm.ColourIndex >= 0 && tm.ColourIndex < 16 {
			if _, err := rs.Tags.UpdateTagColour(userID, tm.Name, tm.ColourIndex); err != nil && !errors.Is(err, store.ErrNotFound) {
				// ErrNotFound: deleted again meanwhile; nothing to colour.
				return created, fmt.Errorf("setting tag colour: %w", err)
			}
		}
	}
	return created, nil
}
