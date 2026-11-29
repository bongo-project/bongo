package export

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Entry kinds in the manifest.
const (
	KindMail     = "mail"
	KindContacts = "contacts"
	KindCalendar = "calendar"
)

// manifestFormatVersion is the format_version of manifest.json.
const manifestFormatVersion = 1

const maxNameRunes = 64

// diskCheckEvery is how many messages a build writes between two disk checks.
// The check is also made before each mailbox, the contacts and each calendar.
const diskCheckEvery = 100

// checkDisk fails the build while the disk is low, so a large export cannot
// fill the disk that mail delivery needs; runBuild then removes the partial
// file and marks the export failed.
func (m *Manager) checkDisk() error {
	if m.cfg.LowDisk != nil && m.cfg.LowDisk() {
		return ErrLowDisk
	}
	return nil
}

// ManifestFile describes one entry of the archive.
type ManifestFile struct {
	Path         string `json:"path"`
	Kind         string `json:"kind"`
	Name         string `json:"name,omitempty"`
	Count        int    `json:"count"`
	Bytes        int64  `json:"bytes"`
	SHA256       string `json:"sha256"`
	Subscription bool   `json:"subscription,omitempty"`
}

// ManifestExcluded names data that is deliberately not in the archive.
type ManifestExcluded struct {
	What   string `json:"what"`
	Reason string `json:"reason"`
}

// Manifest is manifest.json, the last entry of the archive. It does not list
// itself.
type Manifest struct {
	FormatVersion    int                `json:"format_version"`
	UserID           string             `json:"user_id"`
	CreatedAt        time.Time          `json:"created_at"`
	RequestedByAdmin bool               `json:"requested_by_admin"`
	Files            []ManifestFile     `json:"files"`
	MissingBlobs     int                `json:"missing_blobs"`
	Excluded         []ManifestExcluded `json:"excluded"`
	Notes            []string           `json:"notes"`
}

type buildCounts struct {
	files, messages, missing int
}

// SanitiseName maps every rune outside [A-Za-z0-9._-] to "_" and caps the
// length, so a mailbox or calendar name never becomes a path element of its
// own. The manifest keeps the original name.
func SanitiseName(name string) string {
	var b strings.Builder
	n := 0
	for _, r := range name {
		if n == maxNameRunes {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		n++
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

func entryName(dir string, n int, name, ext string) string {
	return fmt.Sprintf("%s/%03d-%s%s", dir, n, SanitiseName(name), ext)
}

// countWriter counts and hashes what passes through it.
type countWriter struct {
	n int64
	h hash.Hash
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	c.h.Write(p)
	return len(p), nil
}

// build writes the archive to part and returns its size and SHA-256. The ZIP is
// written entry by entry through a file, so memory holds one message at a time.
func (m *Manager) build(ctx context.Context, rec *Record, part string) (size int64, sum string, counts buildCounts, err error) {
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- validated ids
	if err != nil {
		return 0, "", counts, fmt.Errorf("creating archive: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	whole := &countWriter{h: sha256.New()}
	bw := bufio.NewWriterSize(io.MultiWriter(f, whole), 256<<10)
	zw := zip.NewWriter(bw)

	manifest := &Manifest{
		FormatVersion:    manifestFormatVersion,
		UserID:           rec.UserID,
		CreatedAt:        rec.CreatedAt.UTC(),
		RequestedByAdmin: rec.RequestedBy != rec.UserID,
		Files:            []ManifestFile{},
		Excluded: []ManifestExcluded{
			{What: "shared folders", Reason: "not the account's own data"},
			{What: "shared address books", Reason: "not the account's own data"},
			{What: "shared calendars", Reason: "not the account's own data"},
		},
		Notes: []string{
			"Message flags and tags are not included, so every message is written byte for byte.",
			"The export is not a snapshot: mail that arrives while it is built may or may not be included.",
			"The mbox files use the mboxrd format; bongo-import mbox reads them back.",
		},
	}

	if err := m.buildMail(ctx, zw, rec, manifest, &counts); err != nil {
		return 0, "", counts, err
	}
	if err := m.buildContacts(ctx, zw, rec, manifest); err != nil {
		return 0, "", counts, err
	}
	if err := m.buildCalendars(ctx, zw, rec, manifest); err != nil {
		return 0, "", counts, err
	}
	// A build cancelled or short of disk at the very end is not offered.
	if err := ctx.Err(); err != nil {
		return 0, "", counts, err
	}
	if err := m.checkDisk(); err != nil {
		return 0, "", counts, err
	}
	counts.files = len(manifest.Files)
	manifest.MissingBlobs = counts.missing

	mw, err := zw.CreateHeader(&zip.FileHeader{Name: "manifest.json", Method: zip.Deflate, Modified: rec.CreatedAt})
	if err != nil {
		return 0, "", counts, fmt.Errorf("manifest entry: %w", err)
	}
	enc := json.NewEncoder(mw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(manifest); err != nil {
		return 0, "", counts, fmt.Errorf("writing manifest: %w", err)
	}
	if err := zw.Close(); err != nil {
		return 0, "", counts, fmt.Errorf("closing archive: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return 0, "", counts, fmt.Errorf("flushing archive: %w", err)
	}
	if err := f.Sync(); err != nil {
		return 0, "", counts, fmt.Errorf("syncing archive: %w", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return 0, "", counts, fmt.Errorf("closing archive file: %w", err)
	}
	return whole.n, hex.EncodeToString(whole.h.Sum(nil)), counts, nil
}

// addEntry writes one archive entry through fn and records it in the manifest.
func addEntry(zw *zip.Writer, rec *Record, man *Manifest, f ManifestFile, fn func(w io.Writer) (int, error)) error {
	w, err := zw.CreateHeader(&zip.FileHeader{Name: f.Path, Method: zip.Deflate, Modified: rec.CreatedAt})
	if err != nil {
		return fmt.Errorf("creating entry: %w", err)
	}
	cw := &countWriter{h: sha256.New()}
	n, err := fn(io.MultiWriter(w, cw))
	if err != nil {
		return err
	}
	f.Count = n
	f.Bytes = cw.n
	f.SHA256 = hex.EncodeToString(cw.h.Sum(nil))
	man.Files = append(man.Files, f)
	return nil
}

func (m *Manager) buildMail(ctx context.Context, zw *zip.Writer, rec *Record, man *Manifest, counts *buildCounts) error {
	if m.cfg.Mailboxes == nil {
		return nil
	}
	boxes, err := m.cfg.Mailboxes.ListMailboxes(rec.UserID)
	if err != nil {
		return fmt.Errorf("listing mailboxes: %w", err)
	}
	sort.Slice(boxes, func(i, j int) bool { return boxes[i].Name < boxes[j].Name })
	for i, box := range boxes {
		if err := m.checkDisk(); err != nil {
			return err
		}
		name := box.Name
		err := addEntry(zw, rec, man, ManifestFile{Path: entryName("mail", i+1, name, ".mbox"), Kind: KindMail, Name: name},
			func(w io.Writer) (int, error) {
				return m.writeMailbox(ctx, w, rec.UserID, name, counts)
			})
		if err != nil {
			return err
		}
	}
	return nil
}

// writeMailbox writes one mailbox as mboxrd, in uid order, one message at a time.
func (m *Manager) writeMailbox(ctx context.Context, w io.Writer, userID, mailbox string, counts *buildCounts) (int, error) {
	msgs, err := m.cfg.Mailboxes.ListMessages(userID, mailbox)
	if err != nil {
		return 0, fmt.Errorf("listing messages: %w", err)
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].Uid < msgs[j].Uid })
	bw := bufio.NewWriterSize(w, 64<<10)
	written := 0
	for i, msg := range msgs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if i > 0 && i%diskCheckEvery == 0 {
			if err := m.checkDisk(); err != nil {
				return 0, err
			}
		}
		raw, ok := m.rawMessage(userID, msg.MailGuid)
		if !ok {
			counts.missing++
			continue
		}
		if err := WriteMboxMessage(bw, raw, time.Unix(msg.InternalDate, 0)); err != nil {
			return 0, fmt.Errorf("writing message: %w", err)
		}
		written++
		counts.messages++
	}
	if err := bw.Flush(); err != nil {
		return 0, err
	}
	return written, nil
}

// rawMessage returns the whole message of guid, or false when its record or a
// blob is missing. A missing one is counted by the caller, never fatal.
func (m *Manager) rawMessage(userID, guid string) ([]byte, bool) {
	if m.cfg.Pebble == nil || m.cfg.Blobs == nil {
		return nil, false
	}
	data, err := m.cfg.Pebble.Get([]byte("/user/" + userID + "/mail/" + guid))
	if err != nil {
		return nil, false
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(data, &meta); err != nil {
		return nil, false
	}
	raw, err := store.FullRawMessage(&meta, func(hash string) ([]byte, error) {
		rc, err := m.cfg.Blobs.Get(hash)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	})
	if err != nil {
		return nil, false
	}
	return raw, true
}

func (m *Manager) buildContacts(ctx context.Context, zw *zip.Writer, rec *Record, man *Manifest) error {
	if m.cfg.Contacts == nil || m.cfg.WriteVCards == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.checkDisk(); err != nil {
		return err
	}
	contacts, _, err := m.cfg.Contacts.List(rec.UserID, 0, 0)
	if err != nil {
		return fmt.Errorf("listing contacts: %w", err)
	}
	return addEntry(zw, rec, man, ManifestFile{Path: "contacts/contacts.vcf", Kind: KindContacts, Name: "contacts"},
		func(w io.Writer) (int, error) {
			if err := m.cfg.WriteVCards(w, contacts); err != nil {
				return 0, fmt.Errorf("writing contacts: %w", err)
			}
			return len(contacts), nil
		})
}

type calendarFile struct {
	cal    *bongov1.Calendar
	events []*bongov1.Event
	tasks  []*bongov1.Task
}

func (m *Manager) buildCalendars(ctx context.Context, zw *zip.Writer, rec *Record, man *Manifest) error {
	if m.cfg.Calendars == nil || m.cfg.CalendarICS == nil {
		return nil
	}
	cals, err := m.cfg.Calendars.List(rec.UserID)
	if err != nil {
		return fmt.Errorf("listing calendars: %w", err)
	}
	var events []*bongov1.Event
	if m.cfg.Events != nil {
		if events, _, err = m.cfg.Events.ListAll(rec.UserID, 0, 0); err != nil {
			return fmt.Errorf("listing events: %w", err)
		}
	}
	var tasks []*bongov1.Task
	if m.cfg.Tasks != nil {
		if tasks, err = m.cfg.Tasks.ListAll(rec.UserID); err != nil {
			return fmt.Errorf("listing tasks: %w", err)
		}
	}
	files := groupCalendars(cals, events, tasks)
	for i, cf := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.checkDisk(); err != nil {
			return err
		}
		mf := ManifestFile{
			Path: entryName("calendars", i+1, cf.cal.Name, ".ics"), Kind: KindCalendar,
			Name: cf.cal.Name, Subscription: store.IsSubscribed(cf.cal),
		}
		err := addEntry(zw, rec, man, mf, func(w io.Writer) (int, error) {
			b, err := m.cfg.CalendarICS(cf.events, cf.tasks)
			if err != nil {
				return 0, fmt.Errorf("encoding calendar: %w", err)
			}
			if _, err := w.Write(b); err != nil {
				return 0, err
			}
			return len(cf.events) + len(cf.tasks), nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// groupCalendars files every event and task under one of the user's own
// calendars. A record with no calendar id, or one that names a calendar that
// no longer exists, goes to the default event calendar (tasks: the first
// calendar that holds tasks), so nothing is dropped; with no such calendar an
// "Unfiled" one is made.
func groupCalendars(cals []*bongov1.Calendar, events []*bongov1.Event, tasks []*bongov1.Task) []*calendarFile {
	var files []*calendarFile
	byID := map[string]*calendarFile{}
	for _, c := range cals {
		cf := &calendarFile{cal: c}
		files = append(files, cf)
		byID[c.Guid] = cf
	}
	unfiled := func() *calendarFile {
		cf := &calendarFile{cal: &bongov1.Calendar{Guid: "unfiled", Name: "Unfiled", Components: []string{store.ComponentEvent, store.ComponentTodo}}}
		files = append(files, cf)
		byID["unfiled"] = cf
		return cf
	}
	pick := func(id, comp string) *calendarFile {
		if cf, ok := byID[id]; ok && store.CalendarAllows(cf.cal, comp) {
			return cf
		}
		for _, cf := range files {
			if store.CalendarAllows(cf.cal, comp) && !store.IsSubscribed(cf.cal) {
				return cf
			}
		}
		if cf, ok := byID["unfiled"]; ok {
			return cf
		}
		return unfiled()
	}
	for _, e := range events {
		cf := pick(e.CalendarId, store.ComponentEvent)
		cf.events = append(cf.events, e)
	}
	for _, t := range tasks {
		cf := pick(t.CalendarId, store.ComponentTodo)
		cf.tasks = append(cf.tasks, t)
	}
	slices.SortStableFunc(files, func(a, b *calendarFile) int {
		return strings.Compare(a.cal.Guid, b.cal.Guid)
	})
	return files
}
