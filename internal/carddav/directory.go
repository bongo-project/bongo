package carddav

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav/carddav"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"

	webdav "github.com/emersion/go-webdav"
)

// The Directory book is a read-only address book every user has, listing the
// accounts of their own domain (and, with LDAP, directory entries). It is not a
// stored book: it has no key, no record and no grants.
//
//   - Its segment is the reserved word "directory", compared exactly. No own
//     book can use it (store.CanonicalAddressBookSegment refuses it), and it is
//     not 32 hex, so no grant can name it: it is not shareable.
//   - The domain is read from the authenticated user's profile on every
//     request through DirectorySource.DomainOf, never from the path.
//   - Every write is refused with 403, by the backend and, before go-webdav
//     runs, by DirectoryGuard.
//   - Object names and UIDs derive from the address, so no user id leaves the
//     server.
//   - The merged listing is cached per domain for directoryTTL so a multiget
//     REPORT (one GetAddressObject per href) does not rescan.
const (
	directorySegment = "directory"
	directoryName    = "Directory"
	directoryDesc    = "Accounts of your domain"
	directoryTTL     = 60 * time.Second
	// maxDirectoryDomains bounds the per-domain cache.
	maxDirectoryDomains = 64
	maxDirectoryText    = 256
)

// DirectoryEntry is one account of the Directory book.
type DirectoryEntry struct {
	// Address is the lower-case address.
	Address     string
	DisplayName string
	// Kind is "" for a person, "resource" or "shared".
	Kind         string
	ResourceType string // "room" or "equipment" for a resource
	// Locale is the interface language of the account, for the note of a
	// resource or shared inbox. Empty means English.
	Locale string
}

// DirectorySource supplies the Directory book. Implemented by the agent.
type DirectorySource interface {
	// DomainOf is the primary-address domain of the user, read from the
	// stored profile ("" when there is none).
	DomainOf(userID string) (string, error)
	// Entries lists the enabled accounts of one domain (local users, then
	// directory entries not already local).
	Entries(domain string) ([]DirectoryEntry, error)
}

// SetDirectory enables the Directory book. Without it the book is neither
// listed nor served and its path answers 404. Call before serving.
func (b *Backend) SetDirectory(src DirectorySource) {
	b.dir = &directoryCache{src: src, now: time.Now}
}

var errDirectoryReadOnly = errors.New("the Directory address book is read-only")

func forbidDirectory() error {
	return webdav.NewHTTPError(http.StatusForbidden, errDirectoryReadOnly)
}

func directoryBook(userID string) carddav.AddressBook {
	return carddav.AddressBook{
		Path:        bookPath(userID, directorySegment),
		Name:        directoryName,
		Description: directoryDesc,
	}
}

// directoryCache holds the listing of each domain for directoryTTL.
type directoryCache struct {
	src DirectorySource
	now func() time.Time

	mu       sync.Mutex
	m        map[string]*directoryListing
	inflight map[string]*directoryFlight
}

type directoryListing struct {
	entries []DirectoryEntry // sorted by address
	byName  map[string]int   // object name (without .vcf) to index
	fetched time.Time
}

type directoryFlight struct {
	done chan struct{}
	l    *directoryListing
	err  error
}

// listing returns the cached listing of the user's domain, filling it once
// however many requests arrive together. An error is never cached.
func (c *directoryCache) listing(userID string) (*directoryListing, error) {
	domain, err := c.src.DomainOf(userID)
	if err != nil {
		return nil, fmt.Errorf("reading directory domain: %w", err)
	}
	domain = strings.ToLower(domain)
	if domain == "" {
		return &directoryListing{byName: map[string]int{}, fetched: c.now()}, nil
	}
	c.mu.Lock()
	if l, ok := c.m[domain]; ok && c.now().Sub(l.fetched) < directoryTTL {
		c.mu.Unlock()
		return l, nil
	}
	if f, ok := c.inflight[domain]; ok {
		c.mu.Unlock()
		<-f.done
		return f.l, f.err
	}
	if c.inflight == nil {
		c.inflight = make(map[string]*directoryFlight)
	}
	f := &directoryFlight{done: make(chan struct{})}
	c.inflight[domain] = f
	c.mu.Unlock()

	f.l, f.err = c.fill(domain)

	c.mu.Lock()
	delete(c.inflight, domain)
	if f.err == nil {
		c.putLocked(domain, f.l)
	}
	c.mu.Unlock()
	close(f.done)
	return f.l, f.err
}

func (c *directoryCache) fill(domain string) (*directoryListing, error) {
	entries, err := c.src.Entries(domain)
	if err != nil {
		return nil, fmt.Errorf("listing directory: %w", err)
	}
	suffix := "@" + domain
	l := &directoryListing{byName: make(map[string]int, len(entries)), fetched: c.now()}
	for _, e := range entries {
		e.Address = strings.ToLower(strings.TrimSpace(e.Address))
		// The source is trusted to scope by domain; this is the second line.
		if !strings.HasSuffix(e.Address, suffix) || strings.Count(e.Address, "@") != 1 || len(e.Address) == len(suffix) {
			continue
		}
		name := directoryObjectName(e.Address)
		if _, dup := l.byName[name]; dup {
			continue
		}
		l.byName[name] = len(l.entries)
		l.entries = append(l.entries, e)
	}
	return l, nil
}

func (c *directoryCache) putLocked(domain string, l *directoryListing) {
	if c.m == nil {
		c.m = make(map[string]*directoryListing)
	}
	if _, ok := c.m[domain]; !ok && len(c.m) >= maxDirectoryDomains {
		for k, v := range c.m {
			if c.now().Sub(v.fetched) >= directoryTTL {
				delete(c.m, k)
			}
		}
		for k := range c.m {
			if len(c.m) < maxDirectoryDomains {
				break
			}
			delete(c.m, k)
		}
	}
	c.m[domain] = l
}

func directoryHash(address string) [sha256.Size]byte {
	return sha256.Sum256([]byte(strings.ToLower(address)))
}

// directoryObjectName is the object name (without .vcf) of an address.
func directoryObjectName(address string) string {
	h := directoryHash(address)
	return hex.EncodeToString(h[:])[:32]
}

// directoryUID is a UUID derived from the same hash.
func directoryUID(address string) string {
	sum := directoryHash(address)
	h := hex.EncodeToString(sum[:])
	return "urn:uuid:" + h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// cleanDirectoryText strips control characters (a directory value may hold a
// line break) and caps the value at 256 runes.
func cleanDirectoryText(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if utf8.RuneCountInString(s) > maxDirectoryText {
		s = string([]rune(s)[:maxDirectoryText])
	}
	return s
}

// sharedInboxNoteKey is the catalogue key for the note of a shared inbox; the
// note of a room or equipment reuses the calendar resource keys.
const sharedInboxNoteKey = "carddav.directorySharedInbox"

// directoryNote is the note a client shows for a resource or shared account,
// in the account's own language. KIND alone is not enough: clients mostly
// ignore it.
func directoryNote(e DirectoryEntry) string {
	locale := e.Locale
	if locale == "" {
		locale = "en"
	}
	switch {
	case e.Kind == "resource" && e.ResourceType == "equipment":
		return i18n.T(locale, "calendar.resourceEquipment")
	case e.Kind == "resource":
		return i18n.T(locale, "calendar.resourceRoom")
	case e.Kind == store.SharedInboxKind:
		return i18n.T(locale, sharedInboxNoteKey)
	}
	return ""
}

// directoryObject builds the card of one entry. VERSION 3.0 with FN, EMAIL and
// UID; a room is KIND:location and equipment KIND:device (RFC 6869), a shared
// inbox has no KIND, and each of them carries a NOTE.
func directoryObject(userID string, e DirectoryEntry, mod time.Time) (*carddav.AddressObject, error) {
	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "3.0")
	name := cleanDirectoryText(e.DisplayName)
	if name == "" {
		name = e.Address
	}
	card.SetValue(vcard.FieldFormattedName, name)
	card.Set(vcard.FieldEmail, &vcard.Field{Value: e.Address, Params: vcard.Params{vcard.ParamType: {"INTERNET"}}})
	card.SetValue(vcard.FieldUID, directoryUID(e.Address))
	switch {
	case e.Kind == "resource" && e.ResourceType == "equipment":
		card.SetValue(vcard.FieldKind, "device")
	case e.Kind == "resource":
		card.SetValue(vcard.FieldKind, "location")
	}
	if note := directoryNote(e); note != "" {
		card.SetValue(vcard.FieldNote, note)
	}
	var buf bytes.Buffer
	if err := vcard.NewEncoder(&buf).Encode(card); err != nil {
		return nil, fmt.Errorf("encoding directory card: %w", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return &carddav.AddressObject{
		Path:    objectPath(userID, directorySegment, directoryObjectName(e.Address)),
		Card:    card,
		ModTime: mod,
		ETag:    hex.EncodeToString(sum[:]),
	}, nil
}

func (b *Backend) directoryObject(t *bookTarget, name string) (*carddav.AddressObject, error) {
	l, err := b.dir.listing(t.user)
	if err != nil {
		return nil, err
	}
	i, ok := l.byName[name]
	if !ok {
		return nil, webdav.NewHTTPError(http.StatusNotFound, errors.New("contact not found"))
	}
	return directoryObject(t.user, l.entries[i], l.fetched)
}

func (b *Backend) directoryObjects(t *bookTarget) ([]carddav.AddressObject, error) {
	l, err := b.dir.listing(t.user)
	if err != nil {
		return nil, err
	}
	out := make([]carddav.AddressObject, 0, len(l.entries))
	for _, e := range l.entries {
		obj, err := directoryObject(t.user, e, l.fetched)
		if err != nil {
			continue
		}
		out = append(out, *obj)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// DirectoryGuard answers 403 to every request that would change the Directory
// book, before go-webdav runs. go-webdav answers PROPPATCH on a collection
// with a 207 holding 405s and would treat MKCOL, MOVE and COPY as ordinary
// requests, so the refusal cannot be left to the backend. The answer is the
// same whichever user segment the path carries: it says nothing about what
// exists. A MOVE or COPY is also refused when its Destination is in the book.
func DirectoryGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPPATCH", "MKCOL", "PUT", "DELETE", "MOVE", "COPY", "LOCK", "UNLOCK", "PATCH", "POST":
			if inDirectoryBook(r.URL.Path) || inDirectoryBook(destinationPath(r)) {
				http.Error(w, errDirectoryReadOnly.Error(), http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// destinationPath is the decoded path of a Destination header, or "".
func destinationPath(r *http.Request) string {
	d := r.Header.Get("Destination")
	if d == "" {
		return ""
	}
	u, err := url.Parse(d)
	if err != nil {
		// Unparseable: refuse rather than guess where it points.
		return "/addressbooks/" + directorySegment
	}
	return u.Path
}

// inDirectoryBook reports whether p names the Directory book or something in
// it. p is the decoded path (so percent-encoded letters and slashes are already
// plain). It is cleaned first, so empty segments ("//"), "." and ".." cannot
// separate "addressbooks" from "directory", and the comparison ignores case, so
// a spelling go-webdav would route differently is refused as well.
func inDirectoryBook(p string) bool {
	if p == "" {
		return false
	}
	parts := strings.Split(strings.Trim(path.Clean("/"+p), "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "addressbooks") && strings.EqualFold(parts[i+1], directorySegment) {
			return true
		}
	}
	return false
}
