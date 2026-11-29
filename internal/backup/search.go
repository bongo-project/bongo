package backup

import (
	"container/heap"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const (
	// DefaultSearchLimit and MaxSearchLimit bound a search's output.
	DefaultSearchLimit = 100
	MaxSearchLimit     = 1000

	maxManifestBytes = 1 << 20
)

// Query selects messages in a backup. Subject and Sender are
// case-insensitive substrings; Since and Until are RFC 3339 or YYYY-MM-DD
// (an Until date covers that whole day, UTC).
type Query struct {
	User    string
	Subject string
	Sender  string
	Since   string
	Until   string
	Limit   int
	// Logger receives the lines about skipped manifests; nil means the
	// default logger.
	Logger *slog.Logger `json:"-"`
}

// Hit is one message found in a backup.
type Hit struct {
	Date    string `json:"date"`
	From    string `json:"from"`
	Subject string `json:"subject"`
	Mailbox string `json:"mailbox"`
	GUID    string `json:"guid"`
}

// SearchResult is the bounded answer to a search.
type SearchResult struct {
	UserID    string `json:"user_id"`
	Address   string `json:"address"`
	BackupAt  string `json:"backup_created_at"`
	Matched   int    `json:"matched"`
	Truncated bool   `json:"truncated"`
	// SkippedManifests counts manifests in the directory that could not be
	// read or named another user, and were passed over.
	SkippedManifests int   `json:"skipped_manifests"`
	Items            []Hit `json:"items"`
}

// ErrNoBackup means the directory holds no complete backup for the account.
var ErrNoBackup = errors.New("no complete backup found")

// parseTime reads RFC 3339 or YYYY-MM-DD. dateOnly tells the caller which.
func parseTime(s string) (t time.Time, dateOnly bool, err error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, false, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, true, nil
	}
	return time.Time{}, false, fmt.Errorf("date %q is neither RFC 3339 nor YYYY-MM-DD", s)
}

// listBackups returns the complete backups of one user in dir (those with a
// manifest), newest first. A key file with no manifest is ignored. A
// manifest that cannot be read, is damaged or names another user is skipped
// and counted in skipped. Restore uses the same listing to choose a run by
// its timestamp.
func listBackups(t *tree, userID string) (out []Manifest, skipped int, err error) {
	dir := usersDir + "/" + userID
	d, err := t.root.Open(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, 0, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names {
		if !strings.HasPrefix(n, "manifest-") || !strings.HasSuffix(n, ".json") {
			continue
		}
		m, err := readManifest(t, dir+"/"+n)
		if err != nil || m.UserID != userID {
			skipped++
			continue
		}
		out = append(out, *m)
	}
	return out, skipped, nil
}

func readManifest(t *tree, name string) (*Manifest, error) {
	f, err := t.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("manifest over %d bytes", maxManifestBytes)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decoding manifest: %w", err)
	}
	if m.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("format version %d is not supported", m.FormatVersion)
	}
	if !safeID(m.UserID) || !safeID(m.KeyFile) {
		return nil, errors.New("manifest names an unsafe path")
	}
	return &m, nil
}

// findUser picks the newest backup whose manifest names who (an address or a
// user id), reading manifests only, never the live store: the account may be
// deleted by now. A damaged or foreign manifest (or a user directory that
// cannot be listed) is skipped and logged by user id, so one bad file does
// not stop searches of every other account.
func findUser(t *tree, who string, logger *slog.Logger) (*Manifest, int, error) {
	who = strings.ToLower(strings.TrimSpace(who))
	d, err := t.root.Open(usersDir)
	if err != nil {
		return nil, 0, err
	}
	ids, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, 0, err
	}
	var best *Manifest
	skippedTotal := 0
	for _, id := range ids {
		if !safeID(id) {
			continue
		}
		ms, skipped, err := listBackups(t, id)
		if err != nil {
			skipped = 1
		}
		if skipped > 0 {
			skippedTotal += skipped
			logger.Warn("backup: search skipped unreadable manifests", "user_id", id, "count", skipped)
		}
		for i := range ms {
			m := ms[i]
			if strings.ToLower(m.UserID) == who || strings.ToLower(m.Address) == who {
				if best == nil || m.CreatedAt > best.CreatedAt {
					b := m
					best = &b
				}
				break // newest of this user is first
			}
		}
	}
	if best == nil {
		return nil, skippedTotal, ErrNoBackup
	}
	return best, skippedTotal, nil
}

// Search lists messages in the newest complete backup of q.User found in dir.
//
// The key file is read twice, each time hashed and checked against the
// manifest. The first pass records which mailboxes list each message (a
// guid and a mailbox name per message, nothing more); the second reads the
// MailMeta records, applies the filters as it goes and keeps only the limit
// newest hits in a heap, so memory does not grow with subjects and senders.
func Search(dir string, q Query, forbidden ...string) (*SearchResult, error) {
	logger := q.Logger
	if logger == nil {
		logger = slog.Default()
	}
	v, err := validateDir(dir, false, forbidden...)
	if err != nil {
		return nil, err
	}
	t, err := openTree(v, false)
	if err != nil {
		return nil, err
	}
	defer t.Close()

	var since, until time.Time
	if q.Since != "" {
		since, _, err = parseTime(q.Since)
		if err != nil {
			return nil, err
		}
	}
	if q.Until != "" {
		var dateOnly bool
		until, dateOnly, err = parseTime(q.Until)
		if err != nil {
			return nil, err
		}
		if dateOnly {
			until = until.Add(24*time.Hour - time.Nanosecond)
		}
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}

	m, skipped, err := findUser(t, q.User, logger)
	if err != nil {
		return nil, err
	}
	keyPath := usersDir + "/" + m.UserID + "/" + m.KeyFile

	// Pass 1: which mailboxes list each guid.
	mailboxes := map[string][]string{}
	intern := map[string]string{}
	mailPrefix := "/user/" + m.UserID + "/mailbox/"
	err = readKeyFile(t, keyPath, m.KeyFileSHA256, func(k, v []byte) {
		ks := string(k)
		rest, ok := strings.CutPrefix(ks, mailPrefix)
		if !ok {
			return
		}
		i := strings.LastIndex(rest, "/msg/")
		if i <= 0 {
			return
		}
		var mm bongov1.MailboxMessage
		if proto.Unmarshal(v, &mm) != nil || mm.MailGuid == "" {
			return
		}
		name, ok := intern[rest[:i]]
		if !ok {
			name = rest[:i]
			intern[name] = name
		}
		mailboxes[mm.MailGuid] = append(mailboxes[mm.MailGuid], name)
	})
	if err != nil {
		return nil, err
	}

	// Pass 2: filter MailMeta records and keep the newest limit hits.
	sub := strings.ToLower(q.Subject)
	snd := strings.ToLower(q.Sender)
	top := &hitHeap{}
	matched := 0
	err = readKeyFile(t, keyPath, m.KeyFileSHA256, func(k, v []byte) {
		_, guid, ok := parseMailKey(string(k), m.UserID)
		if !ok {
			return
		}
		boxes := mailboxes[guid]
		if len(boxes) == 0 {
			return
		}
		var meta bongov1.MailMeta
		if proto.Unmarshal(v, &meta) != nil {
			return
		}
		if sub != "" && !strings.Contains(strings.ToLower(meta.Subject), sub) {
			return
		}
		if snd != "" && !strings.Contains(strings.ToLower(meta.From), snd) {
			return
		}
		when := time.Unix(meta.ReceivedAt, 0).UTC()
		if !since.IsZero() && when.Before(since) {
			return
		}
		if !until.IsZero() && when.After(until) {
			return
		}
		for _, box := range boxes {
			matched++
			h := scoredHit{Hit: Hit{Date: when.Format(time.RFC3339), From: meta.From, Subject: meta.Subject, Mailbox: box, GUID: guid}, ts: meta.ReceivedAt}
			if top.Len() < limit {
				heap.Push(top, h)
			} else if newer(h, (*top)[0]) {
				(*top)[0] = h
				heap.Fix(top, 0)
			}
		}
	})
	if err != nil {
		return nil, err
	}

	hits := []scoredHit(*top)
	sort.Slice(hits, func(i, j int) bool { return newer(hits[i], hits[j]) })
	res := &SearchResult{UserID: m.UserID, Address: m.Address, BackupAt: m.CreatedAt, Matched: matched,
		Truncated: matched > len(hits), SkippedManifests: skipped, Items: make([]Hit, 0, len(hits))}
	for _, h := range hits {
		res.Items = append(res.Items, h.Hit)
	}
	return res, nil
}

// readKeyFile streams the records of a key file to fn, hashing what it reads,
// and fails with ErrCorrupt when the digest does not match the manifest. fn
// sees records before the digest is known, so a caller keeps nothing it
// would act on until readKeyFile returns nil.
func readKeyFile(t *tree, name, wantSHA256 string, fn func(k, v []byte)) error {
	kf, err := t.root.Open(name)
	if err != nil {
		return fmt.Errorf("opening key file: %w", errors.Join(ErrNoBackup, err))
	}
	defer kf.Close()
	sum := sha256.New()
	kr, err := NewKeyReader(io.TeeReader(kf, sum))
	if err != nil {
		return err
	}
	for {
		k, v, err := kr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		fn(k, v)
	}
	if _, err := io.Copy(io.Discard, kr.r); err != nil { // anything after the last record
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != wantSHA256 {
		return fmt.Errorf("key file digest does not match its manifest: %w", ErrCorrupt)
	}
	return nil
}

type scoredHit struct {
	Hit
	ts int64
}

// newer orders hits newest first, then by guid and mailbox, so the order is
// total and the result does not depend on the order of the file.
func newer(a, b scoredHit) bool {
	if a.ts != b.ts {
		return a.ts > b.ts
	}
	if a.GUID != b.GUID {
		return a.GUID < b.GUID
	}
	return a.Mailbox < b.Mailbox
}

// hitHeap is a min-heap by newer: its root is the oldest hit kept, the one a
// newer hit replaces.
type hitHeap []scoredHit

func (h hitHeap) Len() int           { return len(h) }
func (h hitHeap) Less(i, j int) bool { return newer(h[j], h[i]) }
func (h hitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *hitHeap) Push(x any)        { *h = append(*h, x.(scoredHit)) }
func (h *hitHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// parseMailKey recognises /user/{id}/mail/{guid} for the given user.
func parseMailKey(key, userID string) (string, string, bool) {
	prefix := "/user/" + userID + "/mail/"
	if !strings.HasPrefix(key, prefix) {
		return "", "", false
	}
	guid := key[len(prefix):]
	if guid == "" || strings.Contains(guid, "/") {
		return "", "", false
	}
	return userID, guid, true
}
