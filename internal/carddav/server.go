package carddav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/emersion/go-vcard"
	webdav "github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/davlimit"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Path hierarchy (after stripping /carddav prefix):
// /                               → root (depth 0)
// /{userID}/                      → user principal (depth 1)
// /{userID}/addressbooks/         → address book home set (depth 2)
// /{userID}/addressbooks/{book}/  → address book (depth 3); {book} is "default",
//                                   the 32-hex id of one of the user's books, or
//                                   shared-{owner}-{book} for a book shared with the user
// /{userID}/addressbooks/{book}/{guid}.vcf → address object (depth 4)

// Backend implements the carddav.Backend interface.
type Backend struct {
	contacts *store.ContactStore
	books    *store.AddressBookStore
	search   *store.SearchManager
	logger   *slog.Logger

	// quota gates PUT. Nil means unlimited (dev, tests, edge). DELETE is never
	// gated so a user over quota can still free space.
	quota QuotaChecker

	// storage refuses PUT while the data volume is nearly full. Nil means
	// never refuse. DELETE and reads are not gated.
	storage StorageGate

	// grants resolves address books other users shared with the caller. Nil
	// means no sharing: every shared path answers 404.
	grants BookGrantReader

	// dir serves the read-only Directory book. Nil means the book does not
	// exist: it is not listed and its path answers 404.
	dir *directoryCache
}

// StorageGate is satisfied by *diskspace.Monitor.
type StorageGate interface {
	Low() bool
}

// ErrStorageLow is wrapped into the 507 Insufficient Storage that a PUT
// returns while the server is short of disk space.
var ErrStorageLow = errors.New("insufficient system storage")

// SetStorageGate installs the free-space gate. Call before serving.
func (b *Backend) SetStorageGate(g StorageGate) { b.storage = g }

// QuotaChecker is satisfied by *store.DomainQuotaStore. PUT asks whether the
// stored record (create) or its growth (update) would push the owner's domain
// over quota, the same question the web handlers ask.
type QuotaChecker interface {
	RecipientWouldExceedQuota(userID string, addBytes int64) (bool, error)
}

// ErrStorageQuotaExceeded is wrapped into the 507 Insufficient Storage that a
// PUT returns when the object would not fit in the owner's domain quota.
var ErrStorageQuotaExceeded = errors.New("storage quota exceeded")

// SetQuotaChecker installs the storage-quota checker. Call before serving.
func (b *Backend) SetQuotaChecker(qc QuotaChecker) { b.quota = qc }

// checkQuota refuses a write that would not fit. addBytes is the stored record
// size for a create or the growth of the record for an update; a PUT that does
// not grow the record (addBytes <= 0) is always allowed, even at quota, because
// clients re-PUT the whole object on every edit and a user at quota must be
// able to shrink or fix it. This matches the web handlers. DELETE is never
// gated. The check is best effort: the usage figure is recomputed periodically
// (about ten minutes stale) and concurrent PUTs can overshoot, so it is not a
// hard limit. A checker error fails open, as on the web paths: a transient
// store error must not turn into data loss for a user's contacts.
func (b *Backend) checkQuota(userID string, addBytes int64) error {
	if b.quota == nil || addBytes <= 0 {
		return nil
	}
	exceeds, err := b.quota.RecipientWouldExceedQuota(userID, addBytes)
	if err != nil {
		b.logger.Warn("quota check error (fail open)", "user", userID, "error", err)
		return nil
	}
	if exceeds {
		return webdav.NewHTTPError(http.StatusInsufficientStorage, ErrStorageQuotaExceeded)
	}
	return nil
}

// SetAddressBooks enables books beyond the default one. Without it the backend
// serves the default book only and MKCOL is refused. Call before serving.
func (b *Backend) SetAddressBooks(books *store.AddressBookStore) { b.books = books }

// NewBackend creates a CardDAV backend.
func NewBackend(contacts *store.ContactStore, search *store.SearchManager, logger *slog.Logger) *Backend {
	return &Backend{contacts: contacts, search: search, logger: logger}
}

type ctxKey string

const userIDCtxKey ctxKey = "carddav-user-id"

// WithUserID adds a userID to the context.
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userIDCtxKey, userID)
}

func getUserID(ctx context.Context) string {
	if v, ok := ctx.Value(userIDCtxKey).(string); ok {
		return v
	}
	return ""
}

func userPath(userID string) string {
	return "/carddav/" + userID + "/"
}

func homeSetPath(userID string) string {
	return "/carddav/" + userID + "/addressbooks/"
}

// bookPath is the collection path of a book: store.DefaultAddressBookID for
// the default book, otherwise the book's id.
func bookPath(userID, bookID string) string {
	return "/carddav/" + userID + "/addressbooks/" + bookID + "/"
}

func objectPath(userID, bookID, guid string) string {
	return "/carddav/" + userID + "/addressbooks/" + bookID + "/" + guid + ".vcf"
}

// parseBookPath splits a request path into the user segment, the book segment
// and, for an address object, its file segment. ok is false for any other
// shape. The segments are returned as sent: callers must compare the user with
// the authenticated one and canonicalise the book.
func parseBookPath(p string) (user, seg, object string, ok bool) {
	rest, found := strings.CutPrefix(p, "/carddav/")
	if !found {
		return "", "", "", false
	}
	parts := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	if len(parts) < 3 || len(parts) > 4 || parts[1] != "addressbooks" || parts[0] == "" || parts[2] == "" {
		return "", "", "", false
	}
	if len(parts) == 4 {
		if parts[3] == "" {
			return "", "", "", false
		}
		object = parts[3]
	}
	return parts[0], parts[2], object, true
}

func notFound(msg string) error {
	return webdav.NewHTTPError(http.StatusNotFound, errors.New(msg))
}

// bookTarget is a resolved request path: the authenticated user, whose keyspace
// holds the book (keyOwner: the user for an own book, the owner for a shared
// one), the book id there, the collection segment as it appears in the path, the
// object file segment if any, and the level the user holds on it.
type bookTarget struct {
	user     string
	keyOwner string
	bookID   string
	seg      string
	object   string
	level    string // store.GrantLevelRead or store.GrantLevelWrite
	shared   bool
	// directory marks the read-only Directory book. It has no keyOwner and no
	// stored contacts: every code path that reads or writes b.contacts must
	// branch on it first.
	directory bool
}

func (t *bookTarget) writable() bool { return t.level == store.GrantLevelWrite }

// resolveBook maps a request path to the authenticated user and a book they own
// or hold a share of. The path's user segment must be the authenticated user,
// and the book is read from the owning user's keys, so another user's book id
// answers 404 and never reaches their data. The default book needs no record. A
// missing own book wraps store.ErrAddressBookNotFound. Every failure on a shared
// segment is the same plain 404 and never wraps it: a missing, unshared,
// pending, revoked and malformed share must be indistinguishable.
func (b *Backend) resolveBook(ctx context.Context, p string) (*bookTarget, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}
	user, seg, object, ok := parseBookPath(p)
	if !ok || user != userID {
		return nil, notFound("not found")
	}
	if seg == directorySegment {
		if b.dir == nil {
			return nil, notFound("not found")
		}
		return &bookTarget{user: userID, bookID: directorySegment, seg: directorySegment, object: object, level: store.GrantLevelRead, directory: true}, nil
	}
	if strings.HasPrefix(seg, sharedPrefix) {
		return b.resolveShared(userID, seg, object)
	}
	bookID, ok := store.CanonicalAddressBookSegment(seg)
	if !ok {
		return nil, notFound("not found")
	}
	t := &bookTarget{user: userID, keyOwner: userID, bookID: bookID, seg: bookID, object: object, level: store.GrantLevelWrite}
	if bookID == store.DefaultAddressBookID {
		return t, nil
	}
	if b.books == nil {
		return nil, notFound("not found")
	}
	if _, err := b.books.Get(userID, bookID); err != nil {
		if errors.Is(err, store.ErrAddressBookNotFound) {
			return nil, webdav.NewHTTPError(http.StatusNotFound, err)
		}
		return nil, fmt.Errorf("reading address book: %w", err)
	}
	return t, nil
}

// resolveShared resolves a shared-{owner}-{book} segment. The grant is read on
// every call.
func (b *Backend) resolveShared(userID, seg, object string) (*bookTarget, error) {
	owner, bookID, ok := parseSharedBookSegment(seg)
	if !ok || owner == userID || b.grants == nil || b.books == nil {
		return nil, notFound("not found")
	}
	level, err := b.grants.AddressBookLevel(owner, bookID, userID)
	if err != nil {
		return nil, fmt.Errorf("reading address book grant: %w", err)
	}
	if level != store.GrantLevelRead && level != store.GrantLevelWrite {
		return nil, notFound("not found")
	}
	if _, err := b.books.Get(owner, bookID); err != nil {
		if errors.Is(err, store.ErrAddressBookNotFound) {
			return nil, notFound("not found")
		}
		return nil, fmt.Errorf("reading shared address book: %w", err)
	}
	return &bookTarget{user: userID, keyOwner: owner, bookID: bookID, seg: seg, object: object, level: level, shared: true}, nil
}

// resolveObject is resolveBook for a path that must name an address object.
func (b *Backend) resolveObject(ctx context.Context, p string) (t *bookTarget, guid string, err error) {
	t, err = b.resolveBook(ctx, p)
	if err != nil {
		return nil, "", err
	}
	guid = guidFromPath(t.object)
	if t.object == "" || guid == "" {
		return nil, "", notFound("not found")
	}
	return t, guid, nil
}

var errReadOnlyShare = errors.New("this address book is shared read-only")

// ReadOnlyShare reports whether href names a collection (or an object in one)
// that the authenticated user holds a read-only share of. It feeds the
// privilege filter, which only tells clients not to offer edits: PUT and DELETE
// are refused with 403 by the backend itself.
func (b *Backend) ReadOnlyShare(ctx context.Context, href string) bool {
	t, err := b.resolveBook(ctx, href)
	return err == nil && (t.directory || (t.shared && t.level == store.GrantLevelRead))
}

// CurrentUserPrincipal returns the principal path for the current user.
func (b *Backend) CurrentUserPrincipal(ctx context.Context) (string, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return userPath(userID), nil
}

// AddressBookHomeSetPath returns the address book home set path.
func (b *Backend) AddressBookHomeSetPath(ctx context.Context) (string, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return homeSetPath(userID), nil
}

func defaultAddressBook(userID string) carddav.AddressBook {
	return carddav.AddressBook{
		Path:        bookPath(userID, store.DefaultAddressBookID),
		Name:        "Contacts",
		Description: "Personal contacts",

		MaxResourceSize: davlimit.MaxObjectBytes,
	}
}

func toDAVAddressBook(userID string, ab *bongov1.AddressBook) carddav.AddressBook {
	return carddav.AddressBook{
		Path:        bookPath(userID, ab.Id),
		Name:        ab.Name,
		Description: ab.Description,

		MaxResourceSize: davlimit.MaxObjectBytes,
	}
}

// ListAddressBooks returns the default book and every book the user owns.
func (b *Backend) ListAddressBooks(ctx context.Context) ([]carddav.AddressBook, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}
	out := []carddav.AddressBook{defaultAddressBook(userID)}
	if b.books == nil {
		return out, nil
	}
	books, err := b.books.List(userID)
	if err != nil {
		return nil, fmt.Errorf("listing address books: %w", err)
	}
	for _, ab := range books {
		out = append(out, toDAVAddressBook(userID, ab))
	}
	if b.dir != nil {
		out = append(out, directoryBook(userID))
	}
	return append(out, b.sharedAddressBooks(userID)...), nil
}

// GetAddressBook returns address book metadata, or 404 for a book the user
// does not own.
func (b *Backend) GetAddressBook(ctx context.Context, path string) (*carddav.AddressBook, error) {
	t, err := b.resolveBook(ctx, path)
	if err != nil {
		return nil, err
	}
	if t.object != "" {
		return nil, notFound("not found")
	}
	if t.directory {
		ab := directoryBook(t.user)
		return &ab, nil
	}
	if t.bookID == store.DefaultAddressBookID {
		ab := defaultAddressBook(t.user)
		return &ab, nil
	}
	rec, err := b.books.Get(t.keyOwner, t.bookID)
	if err != nil {
		return nil, notFound("not found")
	}
	ab := toDAVAddressBook(t.user, rec)
	if t.shared {
		ab = b.sharedDAVAddressBook(t.user, t.keyOwner, rec)
	}
	return &ab, nil
}

// CreateAddressBook creates the book named by the last segment of addressBook.Path
// (MKCOL). The stored id is the canonical form of the segment, so a client that
// creates a collection under an upper-case or hyphenated UUID can keep using
// its own URL: every lookup canonicalises the same way. It never overwrites.
// The count check is serialised per node only (see AddressBookStore.Create).
func (b *Backend) CreateAddressBook(ctx context.Context, addressBook *carddav.AddressBook) error {
	userID := getUserID(ctx)
	if userID == "" {
		return fmt.Errorf("no user in context")
	}
	user, seg, object, ok := parseBookPath(addressBook.Path)
	if !ok || object != "" || user != userID {
		return webdav.NewHTTPError(http.StatusForbidden, errors.New("address books are created under your own home set"))
	}
	if strings.EqualFold(seg, directorySegment) || strings.HasPrefix(seg, sharedPrefix) {
		// Constant answer, before any grant is read: the shared- namespace is
		// the server's, so MKCOL there says nothing about what exists.
		return webdav.NewHTTPError(http.StatusForbidden, errors.New("invalid address book name"))
	}
	id, ok := store.CanonicalAddressBookSegment(seg)
	if !ok {
		return webdav.NewHTTPError(http.StatusForbidden, errors.New("invalid address book name"))
	}
	if id == store.DefaultAddressBookID || b.books == nil {
		return webdav.NewHTTPError(http.StatusMethodNotAllowed, errors.New("address book already exists"))
	}
	name := store.CleanAddressBookText(addressBook.Name, store.MaxAddressBookNameLen)
	if name == "" {
		name = "Contacts"
	}
	desc := store.CleanAddressBookText(addressBook.Description, store.MaxAddressBookDescLen)

	_, err := b.books.Create(userID, id, name, desc)
	switch {
	case err == nil:
		b.logger.Info("carddav: address book created", "user", userID, "book", id)
		return nil
	case errors.Is(err, store.ErrAddressBookExists):
		return webdav.NewHTTPError(http.StatusMethodNotAllowed, err)
	case errors.Is(err, store.ErrAddressBookLimit):
		return webdav.NewHTTPError(http.StatusInsufficientStorage, err)
	}
	return fmt.Errorf("creating address book: %w", err)
}

// DeleteAddressBook deletes a book and its contacts. The default book answers
// 403 and an unknown one 404. The delete is resumable and not atomic: see
// store.PurgeAddressBook. A failure part way answers 500 and leaves the book in
// place, so repeating the DELETE finishes the job.
func (b *Backend) DeleteAddressBook(ctx context.Context, path string) error {
	t, err := b.resolveBook(ctx, path)
	if err != nil {
		return err
	}
	if t.object != "" {
		return notFound("not found")
	}
	if t.directory {
		return forbidDirectory()
	}
	if t.shared {
		// A holder of any level may not delete the owner's book, and there is
		// no leave-the-share DELETE: that is done on the shares page.
		return webdav.NewHTTPError(http.StatusForbidden, errors.New("a shared address book cannot be deleted by a recipient"))
	}
	userID, bookID := t.user, t.bookID
	if bookID == store.DefaultAddressBookID {
		return webdav.NewHTTPError(http.StatusForbidden, store.ErrAddressBookProtected)
	}
	err = store.PurgeAddressBook(b.books, b.contacts, userID, bookID)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrAddressBookNotFound):
		return webdav.NewHTTPError(http.StatusNotFound, err)
	case errors.Is(err, store.ErrAddressBookGrantsNotRevoked):
		// The book is gone; the leader's orphan sweep removes what is left.
		b.logger.Warn("carddav: address book deleted but grants not revoked", "user", userID, "book", bookID, "error", err)
	default:
		b.logger.Warn("carddav: address book delete failed", "user", userID, "book", bookID, "error", err)
		return err
	}
	b.logger.Info("carddav: address book deleted", "user", userID, "book", bookID)
	return nil
}

// GetAddressObject returns a single contact as a CardDAV address object. A
// contact filed in another book answers 404 under this path.
func (b *Backend) GetAddressObject(ctx context.Context, path string, req *carddav.AddressDataRequest) (*carddav.AddressObject, error) {
	t, guid, err := b.resolveObject(ctx, path)
	if err != nil {
		return nil, err
	}
	if t.directory {
		return b.directoryObject(ctx, t, guid)
	}

	contact, err := b.contacts.Get(t.keyOwner, guid)
	if err != nil || store.ContactBook(contact) != t.bookID {
		return nil, webdav.NewHTTPError(http.StatusNotFound, errors.New("contact not found"))
	}

	if err := davlimit.Charge(ctx, davlimit.Cost(contact.VcardRaw)); err != nil {
		return nil, err
	}
	return contactToAddressObject(t.user, t.seg, contact)
}

// ListAddressObjects returns the contacts of the book the path names.
func (b *Backend) ListAddressObjects(ctx context.Context, path string, req *carddav.AddressDataRequest) ([]carddav.AddressObject, error) {
	t, err := b.resolveBook(ctx, path)
	if err != nil {
		return nil, err
	}
	if t.object != "" {
		return nil, notFound("not found")
	}
	if t.directory {
		return b.directoryObjects(ctx, t)
	}

	return b.collect(ctx, t, nil)
}

// collect returns the contacts of the book t names that match query, or all of
// them for a nil query. It holds one stored record at a time, and an object
// keeps its card only when the answer carries it. Every object returned is
// charged to the request (internal/davlimit).
func (b *Backend) collect(ctx context.Context, t *bookTarget, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	wantData := davlimit.WantsData(ctx)
	var objects []carddav.AddressObject
	err := b.contacts.EachInBook(ctx, t.keyOwner, t.bookID, func(c *bongov1.Contact) error {
		if query != nil && query.Limit > 0 && len(objects) >= query.Limit {
			return errEnough
		}
		var obj *carddav.AddressObject
		if wantData || query != nil {
			var err error
			if obj, err = contactToAddressObject(t.user, t.seg, c); err != nil {
				return nil
			}
		} else {
			obj = addressObject(t.user, t.seg, c, nil)
		}
		if query != nil {
			// The limit is applied above, over the matches.
			one := *query
			one.Limit = 0
			match, err := carddav.Filter(&one, []carddav.AddressObject{*obj})
			if err != nil {
				return err
			}
			if len(match) == 0 {
				return nil
			}
			obj = &match[0]
		}
		var cost int64
		if wantData {
			cost = davlimit.Cost(c.VcardRaw)
		} else {
			obj.Card = nil
		}
		if err := davlimit.Charge(ctx, cost); err != nil {
			return err
		}
		objects = append(objects, *obj)
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return nil, fmt.Errorf("listing contacts: %w", err)
	}
	return objects, nil
}

// errEnough ends a listing at the limit of its query.
var errEnough = errors.New("enough")

// QueryAddressObjects handles search queries against contacts.
func (b *Backend) QueryAddressObjects(ctx context.Context, path string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	t, err := b.resolveBook(ctx, path)
	if err != nil {
		return nil, err
	}
	if t.object != "" {
		return nil, notFound("not found")
	}
	if t.directory {
		objects, err := b.directoryObjects(ctx, t)
		if err != nil {
			return nil, err
		}
		return carddav.Filter(query, objects)
	}
	return b.collect(ctx, t, query)
}

// PutAddressObject creates or updates a contact from a vCard. The book is
// resolved first, so a PUT into a book that does not exist (or that a
// concurrent DELETE has just removed) answers 409 before anything is written.
// A GUID that already exists in another book answers 409: a PUT never moves a
// contact. An update keeps the contact's book.
func (b *Backend) PutAddressObject(ctx context.Context, path string, card vcard.Card, opts *carddav.PutAddressObjectOptions) (*carddav.AddressObject, error) {
	if b.storage != nil && b.storage.Low() {
		return nil, webdav.NewHTTPError(http.StatusInsufficientStorage, ErrStorageLow)
	}
	t, guid, err := b.resolveObject(ctx, path)
	if err != nil {
		if errors.Is(err, store.ErrAddressBookNotFound) {
			return nil, webdav.NewHTTPError(http.StatusConflict, err)
		}
		return nil, err
	}
	if t.directory {
		return nil, forbidDirectory()
	}
	if !t.writable() {
		return nil, webdav.NewHTTPError(http.StatusForbidden, errReadOnlyShare)
	}
	// Everything below reads and writes the owner's keyspace: for an own book
	// that is the user's, for a shared one the sharer's.
	userID, bookID := t.keyOwner, t.bookID

	// Encode vCard to raw bytes.
	var rawBuf bytes.Buffer
	if err := vcard.NewEncoder(&rawBuf).Encode(card); err != nil {
		return nil, fmt.Errorf("encoding vcard: %w", err)
	}

	contact := &bongov1.Contact{
		Guid:        guid,
		DisplayName: card.PreferredValue(vcard.FieldFormattedName),
		Email:       card.PreferredValue(vcard.FieldEmail),
		Phone:       card.PreferredValue(vcard.FieldTelephone),
		Company:     card.PreferredValue(vcard.FieldOrganization),
		Notes:       card.PreferredValue(vcard.FieldNote),
		VcardRaw:    rawBuf.Bytes(),
	}
	if bookID != store.DefaultAddressBookID {
		contact.AddressbookId = bookID
	}

	// Check if contact exists (update vs create).
	existing, _ := b.contacts.Get(userID, guid)
	if existing == nil && !store.ValidObjectName(guid) {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, errors.New("this object name cannot be used"))
	}
	if existing != nil && store.ContactBook(existing) != bookID {
		if t.shared {
			// The same answer a read share gets: a recipient learns nothing
			// about the owner's other books.
			return nil, webdav.NewHTTPError(http.StatusForbidden, errors.New("not permitted"))
		}
		return nil, webdav.NewHTTPError(http.StatusConflict, errors.New("a contact with this id exists in another address book"))
	}

	// Conditional headers are enforced before any write. See the CalDAV
	// backend for the reasoning; the failure was identical here.
	if err := checkPreconditions(opts, existing); err != nil {
		return nil, err
	}

	// Size the write with the quantity the usage recompute counts: the stored
	// record. A create is the whole record; an update is its growth.
	var addBytes int64
	if existing != nil {
		contact.CreatedAt = existing.CreatedAt
		contact.UpdatedAt = time.Now().Unix()
		addBytes = int64(proto.Size(contact) - proto.Size(existing))
	} else {
		addBytes = store.ContactRecordSize(contact)
	}
	if err := b.checkQuota(userID, addBytes); err != nil {
		return nil, err
	}

	if existing != nil {
		if err := b.contacts.Update(userID, guid, contact); err != nil {
			if errors.Is(err, store.ErrContactGroupTooLarge) {
				return nil, webdav.NewHTTPError(http.StatusForbidden, err)
			}
			return nil, fmt.Errorf("updating contact: %w", err)
		}
		b.logger.Info("carddav: contact updated", "user", t.user, "owner", userID, "guid", guid)
	} else {
		if _, err := b.contacts.Create(userID, contact); err != nil {
			if errors.Is(err, store.ErrContactGroupTooLarge) {
				return nil, webdav.NewHTTPError(http.StatusForbidden, err)
			}
			return nil, fmt.Errorf("creating contact: %w", err)
		}
		b.logger.Info("carddav: contact created", "user", t.user, "owner", userID, "guid", guid)
	}

	return contactToAddressObject(t.user, t.seg, contact)
}

// DeleteAddressObject removes a contact. A contact filed in another book
// answers 404 under this path.
func (b *Backend) DeleteAddressObject(ctx context.Context, path string) error {
	t, guid, err := b.resolveObject(ctx, path)
	if err != nil {
		return err
	}
	if t.directory {
		return forbidDirectory()
	}
	if !t.writable() {
		return webdav.NewHTTPError(http.StatusForbidden, errReadOnlyShare)
	}
	userID := t.keyOwner

	existing, err := b.contacts.Get(userID, guid)
	if err == nil && store.ContactBook(existing) != t.bookID {
		return webdav.NewHTTPError(http.StatusNotFound, errors.New("contact not found"))
	}
	if t.shared && err != nil {
		// A missing contact answers like one filed in another book.
		return webdav.NewHTTPError(http.StatusNotFound, errors.New("contact not found"))
	}

	if err := b.contacts.Delete(userID, guid); err != nil {
		b.logger.Warn("carddav: delete contact failed", "user", t.user, "owner", userID, "guid", guid, "error", err)
		return err
	}
	b.logger.Info("carddav: contact deleted", "user", t.user, "owner", userID, "guid", guid)
	return nil
}

// contactToAddressObject converts a Contact proto to a CardDAV AddressObject.
// seg is the collection segment of the request path, so an object of a shared
// book is addressed under the recipient's shared-... segment.
func contactToAddressObject(userID, seg string, c *bongov1.Contact) (*carddav.AddressObject, error) {
	var card vcard.Card

	if len(c.VcardRaw) > 0 {
		dec := vcard.NewDecoder(bytes.NewReader(c.VcardRaw))
		var err error
		card, err = dec.Decode()
		if err != nil {
			card = nil
		}
	}

	if card == nil {
		card = make(vcard.Card)
		card.SetValue(vcard.FieldVersion, "3.0")
		card.SetValue(vcard.FieldFormattedName, c.DisplayName)
		if c.Email != "" {
			card.Set(vcard.FieldEmail, &vcard.Field{Value: c.Email})
		}
		if c.Phone != "" {
			card.Set(vcard.FieldTelephone, &vcard.Field{Value: c.Phone})
		}
		if c.Company != "" {
			card.Set(vcard.FieldOrganization, &vcard.Field{Value: c.Company})
		}
		if c.Notes != "" {
			card.SetValue(vcard.FieldNote, c.Notes)
		}
	}

	return addressObject(userID, seg, c, card), nil
}

// addressObject describes a contact; card is nil when only its path, time and
// ETag are needed.
func addressObject(userID, seg string, c *bongov1.Contact, card vcard.Card) *carddav.AddressObject {
	modTime := time.Unix(c.UpdatedAt, 0)
	if c.UpdatedAt == 0 {
		modTime = time.Unix(c.CreatedAt, 0)
	}
	return &carddav.AddressObject{
		Path:    objectPath(userID, seg, c.Guid),
		Card:    card,
		ModTime: modTime,
		ETag:    store.ContentETagValue(c.VcardRaw, c.UpdatedAt),
	}
}

// guidFromPath extracts the GUID from a CardDAV path.
func guidFromPath(path string) string {
	if len(path) > 4 && path[len(path)-4:] == ".vcf" {
		path = path[:len(path)-4]
	}
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[i+1:]
		}
	}
	return path
}

// ErrPreconditionFailed is the cause wrapped into every 412 this backend
// returns. go-webdav's HTTPError lives in its internal package, so its status
// code cannot be inspected from outside the library; wrapping a sentinel gives
// callers and tests something stable to match with errors.Is without depending
// on message text.
var ErrPreconditionFailed = errors.New("precondition failed")

// checkPreconditions enforces If-Match and If-None-Match for a PUT.
//
// If-None-Match: * is create-only; If-Match pins the version being replaced.
// Both answer 412 so the client re-reads and retries instead of silently
// overwriting another client's edit. A malformed condition fails rather than
// being ignored: a client that sent a condition it meant must never have the
// write applied unconditionally.
func checkPreconditions(opts *carddav.PutAddressObjectOptions, existing *bongov1.Contact) error {
	if opts == nil {
		return nil
	}

	if opts.IfNoneMatch.IsSet() {
		if !opts.IfNoneMatch.IsWildcard() {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-None-Match supports only *", ErrPreconditionFailed))
		}
		if existing != nil {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-None-Match: * but the object already exists", ErrPreconditionFailed))
		}
	}

	if opts.IfMatch.IsSet() {
		if existing == nil {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-Match on an object that does not exist", ErrPreconditionFailed))
		}
		want := store.ContentETagValue(existing.VcardRaw, existing.UpdatedAt)
		ok, err := opts.IfMatch.MatchETag(want)
		if err != nil {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: malformed If-Match: %v", ErrPreconditionFailed, err))
		}
		if !ok {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-Match does not match the current object", ErrPreconditionFailed))
		}
	}

	return nil
}
