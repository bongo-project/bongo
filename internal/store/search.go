package store

import (
	"container/list"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/index/scorch"
	"github.com/blevesearch/bleve/v2/mapping"
	bolt "go.etcd.io/bbolt"

	"github.com/bongo-project/bongo/internal/observability"
)

// MailDocument is the document structure indexed in Bleve for mail search.
type MailDocument struct {
	Subject       string   `json:"subject"`
	From          string   `json:"from"`
	To            []string `json:"to"`
	Body          string   `json:"body"`
	Date          int64    `json:"date"`
	HasAttachment bool     `json:"has_attachment"`
	SpamScore     float64  `json:"spam_score"`
	Tags          []string `json:"tags"`
}

// SearchResult represents a single search hit.
type SearchResult struct {
	GUID  string
	Score float64
}

// GALEntry represents a Global Address List entry.
type GALEntry struct {
	UserID      string
	Email       string
	DisplayName string
}

// galDocument is the Bleve document for the GAL index.
type galDocument struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

// SearchManager manages per-user Bleve indexes with an LRU cache,
// plus a global GAL index.
type SearchManager struct {
	dataDir  string
	usersDir string

	mu      sync.Mutex
	cond    *sync.Cond // tied to mu; signalled when a pin is released or an entry leaves
	cache   map[string]*list.Element
	lruList *list.List
	maxOpen int

	// openNow and openPeak count indexes actually opened and not yet closed,
	// per manager.
	openNow  int
	openPeak int
	// openedTotal counts every open since the manager was built.
	openedTotal int

	gal bleve.Index
}

type searchEntry struct {
	userID   string
	index    bleve.Index
	lastUsed time.Time
	// refs, cold and removed work as in lruEntry: a pinned index is never
	// evicted, and a cold one (opened by Borrow) closes on its last release.
	refs    int
	cold    bool
	removed bool
}

// DefaultMaxOpenSearchIndexes is the number of per-user search indexes held
// open when storage.max_open_search_indexes is not set.
const DefaultMaxOpenSearchIndexes = 128

// SearchManagerOption configures a SearchManager.
type SearchManagerOption func(*SearchManager)

// WithMaxOpenIndexes sets the maximum number of open per-user search indexes.
// A value below 1 is ignored: a zero limit would evict on every open.
func WithMaxOpenIndexes(n int) SearchManagerOption {
	return func(sm *SearchManager) {
		if n > 0 {
			sm.maxOpen = n
		}
	}
}

// NewSearchManager creates a SearchManager at the given data directory.
func NewSearchManager(dataDir string, opts ...SearchManagerOption) (*SearchManager, error) {
	searchDir := filepath.Join(dataDir, "search")
	usersDir := filepath.Join(searchDir, "users")
	galDir := filepath.Join(searchDir, "gal")

	if err := os.MkdirAll(usersDir, 0o750); err != nil {
		return nil, fmt.Errorf("creating search dirs: %w", err)
	}

	gal, err := openOrCreateIndex(galDir, galIndexMapping(), nil)
	if err != nil {
		return nil, fmt.Errorf("opening GAL index: %w", err)
	}

	sm := &SearchManager{
		dataDir:  searchDir,
		usersDir: usersDir,
		cache:    make(map[string]*list.Element),
		lruList:  list.New(),
		maxOpen:  DefaultMaxOpenSearchIndexes,
		gal:      gal,
	}
	sm.cond = sync.NewCond(&sm.mu)
	for _, opt := range opts {
		opt(sm)
	}
	return sm, nil
}

// IndexMail indexes a mail message for a user.
func (sm *SearchManager) IndexMail(userID, guid string, subject, from string, to []string, body string, receivedAt int64, hasAttachment bool, tags []string, spamScore ...float64) error {
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		return err
	}
	defer release()

	return idx.Index(guid, newMailDocument(subject, from, to, body, receivedAt, hasAttachment, tags, spamScore))
}

// newMailDocument builds the indexed document. The per-message path and the
// loader's batch path both call it, so the two indexes cannot differ in
// content.
func newMailDocument(subject, from string, to []string, body string, receivedAt int64, hasAttachment bool, tags []string, spamScore []float64) MailDocument {
	doc := MailDocument{
		Subject:       subject,
		From:          from,
		To:            to,
		Body:          body,
		Date:          receivedAt,
		HasAttachment: hasAttachment,
		Tags:          tags,
	}
	if len(spamScore) > 0 {
		doc.SpamScore = spamScore[0]
	}
	return doc
}

// Search performs a full-text search in a user's index.
func (sm *SearchManager) Search(userID, query string, limit int) ([]SearchResult, error) {
	idx, release, err := sm.acquireRead(userID)
	if err != nil {
		return nil, err
	}
	defer release()
	if idx == nil {
		return nil, nil
	}

	if limit <= 0 {
		limit = 20
	}

	searchReq := bleve.NewSearchRequestOptions(bleve.NewQueryStringQuery(query), limit, 0, false)
	result, err := idx.Search(searchReq)
	if err != nil {
		return nil, fmt.Errorf("bleve search: %w", err)
	}

	var results []SearchResult
	for _, hit := range result.Hits {
		results = append(results, SearchResult{
			GUID:  hit.ID,
			Score: hit.Score,
		})
	}
	return results, nil
}

// IndexMailPreservingBody re-indexes a message, carrying over whatever body
// text is already in the index rather than blanking it.
//
// Bleve's Index replaces a document; it does not merge. So a caller updating
// only the tags, and passing "" for the body because the body has not changed,
// silently deletes the indexed body -- after which the message is no longer
// findable by anything in its text. Tagging a message destroyed its own
// searchability.
//
// The body is read back from the index rather than re-extracted from the raw
// message on purpose: this carries forward exactly what was there, adds no
// blob read or MIME parse to the tagging path, and cannot start indexing
// bodies that were never indexed in the first place.
//
// If the body cannot be read -- unknown guid, index error -- it falls back to
// empty, which is the behaviour before this existed. Updating the tags matters
// more than preserving the body, so a read failure must not fail the caller.
func (sm *SearchManager) IndexMailPreservingBody(userID, guid string, subject, from string, to []string, receivedAt int64, hasAttachment bool, tags []string, spamScore ...float64) error {
	return sm.IndexMail(userID, guid, subject, from, to, sm.storedBody(userID, guid),
		receivedAt, hasAttachment, tags, spamScore...)
}

// storedBody returns the body text currently indexed for guid, or "".
func (sm *SearchManager) storedBody(userID, guid string) string {
	idx, release, err := sm.acquireRead(userID)
	if err != nil || idx == nil {
		return ""
	}
	defer release()
	req := bleve.NewSearchRequestOptions(bleve.NewDocIDQuery([]string{guid}), 1, 0, false)
	req.Fields = []string{"body"}
	res, err := idx.Search(req)
	if err != nil || len(res.Hits) == 0 {
		return ""
	}
	if v, ok := res.Hits[0].Fields["body"].(string); ok {
		return v
	}
	return ""
}

// IndexProfile indexes a user profile in the Global Address List.
func (sm *SearchManager) IndexProfile(userID, email, displayName string) error {
	doc := galDocument{
		Email:       email,
		DisplayName: displayName,
	}
	return sm.gal.Index(userID, doc)
}

// DeleteProfile removes a user from the Global Address List. Deleting an
// entry that does not exist is not an error.
func (sm *SearchManager) DeleteProfile(userID string) error {
	return sm.gal.Delete(userID)
}

// galOverfetch is how many hits to ask Bleve for per requested result. The
// domain filter below runs after the search, so asking for exactly limit hits
// would return fewer than limit whenever other tenants' entries sort highly.
// Bounded by galMaxFetch so a broad prefix cannot pull the whole index.
const (
	galOverfetch = 10
	galMaxFetch  = 500
)

// SearchGAL searches the Global Address List by prefix, restricted to the
// address domain of callerEmail.
//
// The scoping is the point. This index is global -- every user profile on the
// server is in it, across every hosted domain -- and it backs compose
// autocomplete, so without a filter any authenticated user could enumerate
// every address of every other tenant one prefix at a time. That directly
// contradicts the multi-domain PRD, whose stated goal is full tenant isolation
// where one tenant "cannot see or touch other tenants' users".
//
// callerEmail rather than a bare domain string is deliberate: the caller
// already has the session email to hand, and a signature taking a domain
// invites a call site that passes "" and silently restores the leak. An empty
// or domainless callerEmail returns no results, so the failure mode is an empty
// autocomplete rather than a disclosure.
//
// Single-domain deployments are unaffected: every profile shares the one
// domain, so the filter removes nothing.
func (sm *SearchManager) SearchGAL(prefix string, limit int, callerEmail string) ([]GALEntry, error) {
	if limit <= 0 {
		limit = 10
	}

	callerDomain := addressDomain(callerEmail)
	if callerDomain == "" {
		return nil, nil
	}

	fetch := limit * galOverfetch
	if fetch > galMaxFetch {
		fetch = galMaxFetch
	}

	query := bleve.NewPrefixQuery(prefix)
	searchReq := bleve.NewSearchRequestOptions(query, fetch, 0, false)
	searchReq.Fields = []string{"email", "display_name"}
	result, err := sm.gal.Search(searchReq)
	if err != nil {
		return nil, fmt.Errorf("gal search: %w", err)
	}

	var entries []GALEntry
	for _, hit := range result.Hits {
		entry := GALEntry{UserID: hit.ID}
		if v, ok := hit.Fields["email"].(string); ok {
			entry.Email = v
		}
		if v, ok := hit.Fields["display_name"].(string); ok {
			entry.DisplayName = v
		}
		// Drop other tenants. A hit with no usable email is dropped too: it
		// cannot be shown to the user in any case, and a missing field must
		// never mean "unscoped".
		if addressDomain(entry.Email) != callerDomain {
			continue
		}
		entries = append(entries, entry)
		if len(entries) >= limit {
			break
		}
	}
	return entries, nil
}

// addressDomain returns the lower-cased domain part of an email address, or ""
// when there is not exactly one usable domain part.
func addressDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(email[at+1:]))
}

// ContactDocument is the document structure indexed in Bleve for contact search.
type ContactDocument struct {
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Phone       string `json:"phone"`
	Company     string `json:"company"`
}

// ContactSearchResult represents a single contact search hit.
type ContactSearchResult struct {
	GUID        string
	DisplayName string
	Email       string
	Score       float64
}

// IndexContact indexes a contact for a user.
func (sm *SearchManager) IndexContact(userID, guid, displayName, email, phone, company string) error {
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		return err
	}
	defer release()

	doc := ContactDocument{
		DisplayName: displayName,
		Email:       email,
		Phone:       phone,
		Company:     company,
	}
	return idx.Index("contact:"+guid, doc)
}

// DeleteContactIndex removes a contact from the user's search index.
func (sm *SearchManager) DeleteContactIndex(userID, guid string) error {
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		return err
	}
	defer release()
	return idx.Delete("contact:" + guid)
}

// SearchContacts searches for contacts in a user's index.
func (sm *SearchManager) SearchContacts(userID, query string, limit int) ([]ContactSearchResult, error) {
	idx, release, err := sm.acquireRead(userID)
	if err != nil {
		return nil, err
	}
	defer release()
	if idx == nil {
		return nil, nil
	}

	if limit <= 0 {
		limit = 10
	}

	q := bleve.NewQueryStringQuery(query)
	searchReq := bleve.NewSearchRequestOptions(q, limit, 0, false)
	searchReq.Fields = []string{"display_name", "email"}

	result, err := idx.Search(searchReq)
	if err != nil {
		return nil, fmt.Errorf("bleve contact search: %w", err)
	}

	var results []ContactSearchResult
	for _, hit := range result.Hits {
		// Only include contact documents (prefixed with "contact:").
		if len(hit.ID) < 8 || hit.ID[:8] != "contact:" {
			continue
		}
		r := ContactSearchResult{
			GUID:  hit.ID[8:],
			Score: hit.Score,
		}
		if v, ok := hit.Fields["display_name"].(string); ok {
			r.DisplayName = v
		}
		if v, ok := hit.Fields["email"].(string); ok {
			r.Email = v
		}
		results = append(results, r)
	}
	return results, nil
}

// EventDocument is the document structure indexed in Bleve for event search.
type EventDocument struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Location    string `json:"location"`
	StartTime   int64  `json:"start_time"`
	EndTime     int64  `json:"end_time"`
}

// EventSearchResult represents a single event search hit.
type EventSearchResult struct {
	GUID  string
	Title string
	Score float64
}

// IndexEvent indexes a calendar event for a user.
func (sm *SearchManager) IndexEvent(userID, guid, title, description, location string, startTime, endTime int64) error {
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		return err
	}
	defer release()

	doc := EventDocument{
		Title:       title,
		Description: description,
		Location:    location,
		StartTime:   startTime,
		EndTime:     endTime,
	}
	return idx.Index("event:"+guid, doc)
}

// DeleteEventIndex removes an event from the user's search index.
func (sm *SearchManager) DeleteEventIndex(userID, guid string) error {
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		return err
	}
	defer release()
	return idx.Delete("event:" + guid)
}

// DeleteMailIndex removes a mail document from a user's search index. Mail is
// indexed under the bare guid (see IndexMail), so deletion uses the guid directly.
func (sm *SearchManager) DeleteMailIndex(userID, guid string) error {
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		return err
	}
	defer release()
	return idx.Delete(guid)
}

// SearchEvents searches for events in a user's index.
func (sm *SearchManager) SearchEvents(userID, query string, limit int) ([]EventSearchResult, error) {
	idx, release, err := sm.acquireRead(userID)
	if err != nil {
		return nil, err
	}
	defer release()
	if idx == nil {
		return nil, nil
	}

	if limit <= 0 {
		limit = 20
	}

	q := bleve.NewQueryStringQuery(query)
	searchReq := bleve.NewSearchRequestOptions(q, limit, 0, false)
	searchReq.Fields = []string{"title"}

	result, err := idx.Search(searchReq)
	if err != nil {
		return nil, fmt.Errorf("bleve event search: %w", err)
	}

	var results []EventSearchResult
	for _, hit := range result.Hits {
		if len(hit.ID) < 6 || hit.ID[:6] != "event:" {
			continue
		}
		r := EventSearchResult{
			GUID:  hit.ID[6:],
			Score: hit.Score,
		}
		if v, ok := hit.Fields["title"].(string); ok {
			r.Title = v
		}
		results = append(results, r)
	}
	return results, nil
}

// SearchWithRequest performs a search using a raw Bleve SearchRequest.
// This allows callers to build complex queries (boolean, date range, etc.).
func (sm *SearchManager) SearchWithRequest(userID string, req *bleve.SearchRequest) (*bleve.SearchResult, error) {
	idx, release, err := sm.acquireRead(userID)
	if err != nil {
		return nil, err
	}
	defer release()
	if idx == nil {
		return &bleve.SearchResult{}, nil
	}
	return idx.Search(req)
}

// Close closes all open indexes. It does not wait for pinned entries:
// shutdown stops every worker before it runs, and a leaked pin must not hang it.
func (sm *SearchManager) Close() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	var errs []error
	for sm.lruList.Len() > 0 {
		entry := sm.lruList.Back().Value.(*searchEntry)
		if err := sm.removeLocked(entry); err != nil {
			errs = append(errs, fmt.Errorf("closing search index %q: %w", entry.userID, err))
		}
	}
	sm.cond.Broadcast()

	if err := sm.gal.Close(); err != nil {
		errs = append(errs, fmt.Errorf("closing GAL index: %w", err))
	}

	if len(errs) > 0 {
		return fmt.Errorf("search manager close errors: %v", errs)
	}
	return nil
}

// acquire returns the user's index pinned until release is called, with the
// same rules as MetadataManager.acquire: eviction skips pinned entries, a full
// cache of pinned entries waits for a release, and one pin is never held while
// acquiring another from the same manager. A background acquire (Borrow) does
// not promote a cached entry, and closes an index it opened on the last release.
func (sm *SearchManager) acquire(userID string, background bool) (bleve.Index, func(), error) {
	return sm.acquireMode(userID, background, false)
}

// acquireRead is acquire for a read-only call. A user with no index yet (an
// account that has no mail) gets a nil index and a no-op release, and the call
// creates no directory: callers treat a nil index as empty.
func (sm *SearchManager) acquireRead(userID string) (bleve.Index, func(), error) {
	return sm.acquireMode(userID, false, true)
}

func (sm *SearchManager) acquireMode(userID string, background, readOnly bool) (bleve.Index, func(), error) {
	if !IsValidUserID(userID) {
		return nil, nil, fmt.Errorf("invalid user id")
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	for {
		if elem, ok := sm.cache[userID]; ok {
			entry := elem.Value.(*searchEntry)
			if !background {
				entry.lastUsed = time.Now()
				entry.cold = false
				sm.lruList.MoveToFront(elem)
			}
			entry.refs++
			return entry.index, sm.releaser(entry), nil
		}
		if readOnly {
			if _, err := os.Stat(filepath.Join(sm.usersDir, userID)); errors.Is(err, os.ErrNotExist) {
				return nil, func() {}, nil
			}
		}
		if sm.lruList.Len() < sm.maxOpen {
			break
		}
		if !sm.evictOldestUnpinnedLocked() {
			sm.cond.Wait()
		}
	}

	idxDir := filepath.Join(sm.usersDir, userID)
	idx, err := OpenOrCreateUserIndex(idxDir)
	if err != nil {
		return nil, nil, fmt.Errorf("opening user search index %q: %w", userID, err)
	}
	sm.openNow++
	sm.openedTotal++
	if sm.openNow > sm.openPeak {
		sm.openPeak = sm.openNow
	}

	entry := &searchEntry{userID: userID, index: idx, lastUsed: time.Now(), refs: 1, cold: background}
	if background {
		sm.cache[userID] = sm.lruList.PushBack(entry)
	} else {
		sm.cache[userID] = sm.lruList.PushFront(entry)
	}
	observability.SearchIndexesOpen.Inc()
	return idx, sm.releaser(entry), nil
}

func (sm *SearchManager) releaser(entry *searchEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			sm.mu.Lock()
			defer sm.mu.Unlock()
			entry.refs--
			if entry.refs == 0 && entry.cold && !entry.removed {
				_ = sm.removeLocked(entry)
			}
			sm.cond.Broadcast()
		})
	}
}

// removeLocked drops entry from the cache and closes its index.
func (sm *SearchManager) removeLocked(entry *searchEntry) error {
	if entry.removed {
		return nil
	}
	entry.removed = true
	if elem, ok := sm.cache[entry.userID]; ok && elem.Value.(*searchEntry) == entry {
		sm.lruList.Remove(elem)
		delete(sm.cache, entry.userID)
	}
	observability.SearchIndexesOpen.Dec()
	sm.openNow--
	return entry.index.Close()
}

func (sm *SearchManager) evictOldestUnpinnedLocked() bool {
	for elem := sm.lruList.Back(); elem != nil; elem = elem.Prev() {
		entry := elem.Value.(*searchEntry)
		if entry.refs > 0 {
			continue
		}
		observability.SearchIndexEvictions.Inc()
		_ = sm.removeLocked(entry)
		return true
	}
	return false
}

// PeakOpen returns the most per-user indexes this manager has held open at once.
func (sm *SearchManager) PeakOpen() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.openPeak
}

// OpenedTotal returns how many per-user indexes this manager has opened since
// it was built.
func (sm *SearchManager) OpenedTotal() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.openedTotal
}

// OpenCount returns the number of per-user indexes currently open.
func (sm *SearchManager) OpenCount() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.lruList.Len()
}

// BorrowedMailIndex is a user's search index held for background indexing.
// It is valid until the release function returned with it is called.
type BorrowedMailIndex struct {
	idx bleve.Index
}

// IndexMail indexes a mail message, with the same document as
// SearchManager.IndexMail.
func (b *BorrowedMailIndex) IndexMail(guid, subject, from string, to []string, body string, receivedAt int64, hasAttachment bool, tags []string, spamScore ...float64) error {
	return b.idx.Index(guid, newMailDocument(subject, from, to, body, receivedAt, hasAttachment, tags, spamScore))
}

// BorrowMail returns the user's index for background work (a rebuild) without
// promoting it, and closes it again on release when it had to open it. See
// MetadataManager.Borrow for the rules the caller keeps.
func (sm *SearchManager) BorrowMail(userID string) (*BorrowedMailIndex, func(), error) {
	idx, release, err := sm.acquire(userID, true)
	if err != nil {
		return nil, nil, err
	}
	return &BorrowedMailIndex{idx: idx}, release, nil
}

// DeleteUser closes the user's search index and removes its directory.
//
// Bleve holds file handles and a directory lock, so the index must leave the
// LRU cache before the directory is removed; otherwise a later flush recreates
// segment files under a half-deleted directory. A caller still using the index
// is waited for, and the manager lock is held while the directory goes so
// nobody reopens it in between. Idempotent: a user that was never opened, or
// whose directory is already gone, is not an error.
func (sm *SearchManager) DeleteUser(userID string) error {
	if !IsValidUserID(userID) {
		return fmt.Errorf("invalid user id")
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()
	for {
		elem, ok := sm.cache[userID]
		if !ok {
			break
		}
		entry := elem.Value.(*searchEntry)
		if entry.refs > 0 {
			sm.cond.Wait()
			continue
		}
		if err := sm.removeLocked(entry); err != nil {
			return fmt.Errorf("closing search index %q: %w", userID, err)
		}
		break
	}

	idxDir := filepath.Join(sm.usersDir, userID)
	if err := os.RemoveAll(idxDir); err != nil {
		return fmt.Errorf("removing search index %q: %w", idxDir, err)
	}
	return nil
}

// IndexBoltPageSize is the page size of the root.bolt file of a Bleve index
// created by this binary.
const IndexBoltPageSize = 4096

// init sets the page size bbolt uses for new Bleve index files. bbolt takes
// os.Getpagesize() when it is zero, which is 16 KiB on Apple Silicon and
// 64 KiB on some arm64 Linux kernels, and scorch passes a copy of
// bolt.DefaultOptions to bbolt with no config key to override it: an empty
// per-user index was 256 KiB for that one file. This mutates a process-wide
// variable of a third-party package, the same kind of precedent as ldapauth
// setting ber.MaxPacketLengthBytes. Bleve is the only bbolt user in the binary.
// It runs in init, before any index is opened, and is never written again. An
// existing file keeps the page size in its meta page.
func init() {
	bolt.DefaultOptions.PageSize = IndexBoltPageSize
}

// userIndexConfig is the scorch runtime configuration of a per-user mail index.
// Thousands of small indexes share one process, so each gets one persister
// worker. The segment merge plan stays at scorch's defaults on purpose: a
// tighter plan (3 segments per tier) saved no reproducible disk and made the
// term counts of a per-message and a batched load of one plan differ (counts
// include deleted documents until they merge). It is passed to both New and
// Open, so indexes created before it existed get it too. The measurements are
// in docs/storage.md ("The fixed cost of an account that has mail").
func userIndexConfig() map[string]interface{} {
	return map[string]interface{}{
		"scorchPersisterOptions": map[string]interface{}{
			"NumPersisterWorkers": 1,
		},
	}
}

// OpenOrCreateUserIndex opens the per-user mail index in dir, creating it with
// the mail mapping when it does not exist. It is the one place a per-user index
// is opened, so the storage tool measures what the server builds.
func OpenOrCreateUserIndex(dir string) (bleve.Index, error) {
	return openOrCreateIndex(dir, mailIndexMapping(), userIndexConfig())
}

// CreateUserIndex creates a per-user index in dir under mapping m with the
// per-user scorch settings. It exists for the storage tool's mapping comparison.
func CreateUserIndex(dir string, m mapping.IndexMapping) (bleve.Index, error) {
	return bleve.NewUsing(dir, m, bleve.Config.DefaultIndexType, scorch.Name, userIndexConfig())
}

// openOrCreateIndex opens the index in dir with the runtime config cfg (nil for
// scorch's defaults), or creates it when it does not exist. An existing index
// keeps the page size of its root.bolt, which bbolt reads from the file.
func openOrCreateIndex(dir string, m mapping.IndexMapping, cfg map[string]interface{}) (bleve.Index, error) {
	idx, err := bleve.OpenUsing(dir, cfg)
	if err == nil {
		return idx, nil
	}
	// Create new index.
	idx, err = bleve.NewUsing(dir, m, bleve.Config.DefaultIndexType, scorch.Name, cfg)
	if err != nil {
		return nil, fmt.Errorf("creating bleve index at %s: %w", dir, err)
	}
	return idx, nil
}

func mailIndexMapping() mapping.IndexMapping {
	m := bleve.NewIndexMapping()

	mailMapping := bleve.NewDocumentMapping()

	textField := bleve.NewTextFieldMapping()
	keywordField := bleve.NewKeywordFieldMapping()
	dateField := bleve.NewNumericFieldMapping()
	boolField := bleve.NewBooleanFieldMapping()

	mailMapping.AddFieldMappingsAt("subject", textField)
	mailMapping.AddFieldMappingsAt("from", keywordField)
	mailMapping.AddFieldMappingsAt("to", keywordField)
	mailMapping.AddFieldMappingsAt("body", textField)
	mailMapping.AddFieldMappingsAt("date", dateField)
	mailMapping.AddFieldMappingsAt("has_attachment", boolField)

	spamScoreField := bleve.NewNumericFieldMapping()
	mailMapping.AddFieldMappingsAt("spam_score", spamScoreField)

	tagsField := bleve.NewKeywordFieldMapping()
	mailMapping.AddFieldMappingsAt("tags", tagsField)

	// Contact fields (shared index, contact docs use "contact:" prefix for ID).
	contactNameField := bleve.NewTextFieldMapping()
	contactNameField.Store = true
	contactEmailField := bleve.NewTextFieldMapping()
	contactEmailField.Store = true
	contactPhoneField := bleve.NewTextFieldMapping()
	contactCompanyField := bleve.NewTextFieldMapping()

	mailMapping.AddFieldMappingsAt("display_name", contactNameField)
	mailMapping.AddFieldMappingsAt("email", contactEmailField)
	mailMapping.AddFieldMappingsAt("phone", contactPhoneField)
	mailMapping.AddFieldMappingsAt("company", contactCompanyField)

	// Event fields (shared index, event docs use "event:" prefix for ID).
	eventTitleField := bleve.NewTextFieldMapping()
	eventTitleField.Store = true
	eventDescField := bleve.NewTextFieldMapping()
	eventLocationField := bleve.NewTextFieldMapping()
	eventStartField := bleve.NewNumericFieldMapping()
	eventEndField := bleve.NewNumericFieldMapping()

	mailMapping.AddFieldMappingsAt("title", eventTitleField)
	mailMapping.AddFieldMappingsAt("description", eventDescField)
	mailMapping.AddFieldMappingsAt("location", eventLocationField)
	mailMapping.AddFieldMappingsAt("start_time", eventStartField)
	mailMapping.AddFieldMappingsAt("end_time", eventEndField)

	m.DefaultMapping = mailMapping
	return m
}

func galIndexMapping() mapping.IndexMapping {
	m := bleve.NewIndexMapping()

	galMapping := bleve.NewDocumentMapping()

	emailField := bleve.NewTextFieldMapping()
	emailField.Store = true
	nameField := bleve.NewTextFieldMapping()
	nameField.Store = true

	galMapping.AddFieldMappingsAt("email", emailField)
	galMapping.AddFieldMappingsAt("display_name", nameField)

	m.DefaultMapping = galMapping
	return m
}
