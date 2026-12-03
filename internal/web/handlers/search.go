package handlers

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const searchResultsPerPage = 25

// searchResultLimit is how many hits one search lists, and so the most a
// select-all acts on.
const searchResultLimit = 200

// guidLocator is the part of the mailbox store the search results need.
type guidLocator interface {
	ListGUIDMessages(userID string, guidSet map[string]bool, exclude func(string) bool, keep func(*bongov1.MailboxMessage) bool, offset, limit int) ([]*bongov1.MailboxMessage, []string, int, error)
}

// SearchHandler handles search endpoints.
type SearchHandler struct {
	pebble    *store.PebbleStore
	mailboxes *store.MailboxStore
	search    *store.SearchManager
	// locator finds the folder of each hit; nil when there is no mailbox store.
	locator guidLocator
	tags    *store.TagStore
	// participant serves /search?participant=, which is the mail handler's
	// thread-grouped list. nil leaves the parameter ignored.
	participant http.Handler
}

// NewSearchHandler creates a SearchHandler.
func NewSearchHandler(pebble *store.PebbleStore, mailboxes *store.MailboxStore, search *store.SearchManager) *SearchHandler {
	h := &SearchHandler{
		pebble:    pebble,
		mailboxes: mailboxes,
		search:    search,
	}
	if mailboxes != nil {
		h.locator = mailboxes
	}
	return h
}

// SetTagStore injects the tag store for sidebar rendering.
func (h *SearchHandler) SetTagStore(ts *store.TagStore) { h.tags = ts }

// SetParticipantHandler hands /search?participant= to the mail handler.
func (h *SearchHandler) SetParticipantHandler(fn http.HandlerFunc) { h.participant = fn }

// Search performs a full-text search. A request with a participant parameter is
// the conversations view instead and q is ignored: the header search box sends
// only q, so a new search leaves the view.
func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	if h.participant != nil && r.URL.Query().Has("participant") {
		h.participant.ServeHTTP(w, r)
		return
	}
	userID, email := middleware.UserFromContext(r.Context())
	query := r.URL.Query().Get("q")
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}

	var results []templates.MessageSummary

	located, capped, failed := h.results(userID, query)
	if len(store.PlainSearchWords(query)) == 0 {
		query = ""
	}
	total := len(located)
	totalPages := (total + searchResultsPerPage - 1) / searchResultsPerPage
	if totalPages < 1 {
		totalPages = 1
	}
	offset := (page - 1) * searchResultsPerPage
	end := min(offset+searchResultsPerPage, total)
	locale := middleware.LocaleFromContext(r.Context())
	if offset < total {
		for _, hit := range located[offset:end] {
			if result := h.buildSearchResult(locale, userID, hit); result != nil {
				results = append(results, *result)
			}
		}
	}

	moveTargets := h.moveTargets(userID)
	// A bulk action reloads the list into #main-content, which takes the page
	// without the layout around it.
	if r.Header.Get("HX-Request") == "true" {
		templ.Handler(templates.SearchPage(query, results, page, totalPages, total, capped, moveTargets, failed)).ServeHTTP(w, r)
		return
	}
	mailboxInfos := LoadMailboxInfos(h.mailboxes, userID, "")
	sidebarTags := LoadSidebarTags(h.tags, userID, "")
	templ.Handler(templates.SearchPageFull(query, results, page, totalPages, total, capped, mailboxInfos, sidebarTags, moveTargets, email, failed)).ServeHTTP(w, r)
}

// results runs the search the page shows: the same query rules, the same limit
// and the same location of each hit. Select-all re-runs it on POST, so the set
// acted on cannot drift from the set listed. Nothing searchable is an empty
// result, not a failure; failed is set when the index refused the query.
// capped is set when the index returned the limit's worth of hits, counted
// before the hits are located, so a capped list whose unlocatable hits were
// dropped is still marked as cut off. A failure to find the hits' folders is a
// failure too (class locate), never an empty list.
func (h *SearchHandler) results(userID, query string) (located []locatedHit, capped, failed bool) {
	if len(store.PlainSearchWords(query)) == 0 || h.search == nil {
		return nil, false, false
	}
	hits, err := h.search.Search(userID, query, searchResultLimit)
	if err != nil {
		// The error text can hold the query, so only its class is logged.
		class := "unknown"
		var se *store.SearchError
		if errors.As(err, &se) {
			class = se.Class
		}
		slog.Warn("web: search failed", "user_id", userID, "error_class", class)
		return nil, false, true
	}
	located, err = h.locateHits(userID, hits)
	if err != nil {
		// The error text is not logged: only that locating failed.
		slog.Warn("web: search failed", "user_id", userID, "error_class", "locate")
		return nil, false, true
	}
	return located, len(hits) >= searchResultLimit, false
}

// moveTargets are the real folders of the user a result can be moved to, in
// the order the store lists them. Virtual mailboxes (All Mail, Unread, Starred)
// are views, not folders, and are left out.
func (h *SearchHandler) moveTargets(userID string) []string {
	if h.mailboxes == nil {
		return nil
	}
	boxes, err := h.mailboxes.ListMailboxes(userID)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(boxes))
	for _, mb := range boxes {
		if !store.VirtualMailboxes[mb.Name] {
			names = append(names, mb.Name)
		}
	}
	return names
}

// locatedHit is a search hit together with the folder and uid it sits in.
type locatedHit struct {
	guid    string
	mailbox string
	uid     uint32
	// msg is the folder row: its flags and tags.
	msg *bongov1.MailboxMessage
}

// locateHits keeps the hits that are in a folder of the user, in relevance
// order, each with its folder and uid. A guid in no folder (expunged) is
// dropped. A guid in several folders takes the first row ListGUIDMessages
// returns, which is a stable order. Without a locator there are no results,
// and a lookup error is returned: a hit is never given a guessed folder.
func (h *SearchHandler) locateHits(userID string, hits []store.SearchResult) ([]locatedHit, error) {
	if h.locator == nil || len(hits) == 0 {
		return nil, nil
	}
	guidSet := make(map[string]bool, len(hits))
	for _, hit := range hits {
		guidSet[hit.GUID] = true
	}
	msgs, names, _, err := h.locator.ListGUIDMessages(userID, guidSet, nil, nil, 0, maxMessagePageLimit)
	if err != nil {
		return nil, fmt.Errorf("locating search hits: %w", err)
	}
	type where struct {
		mailbox string
		uid     uint32
		msg     *bongov1.MailboxMessage
	}
	at := make(map[string]where, len(msgs))
	for i, m := range msgs {
		if _, ok := at[m.MailGuid]; !ok {
			at[m.MailGuid] = where{names[i], m.Uid, m}
		}
	}
	located := make([]locatedHit, 0, len(hits))
	for _, hit := range hits {
		if w, ok := at[hit.GUID]; ok {
			located = append(located, locatedHit{hit.GUID, w.mailbox, w.uid, w.msg})
		}
	}
	return located, nil
}

// buildSearchResult reads one hit's display fields from Pebble. A message with
// no subject shows the locale's placeholder.
func (h *SearchHandler) buildSearchResult(locale, userID string, hit locatedHit) *templates.MessageSummary {
	key := fmt.Sprintf("/user/%s/mail/%s", userID, hit.guid)
	data, err := h.pebble.Get([]byte(key))
	if err != nil {
		return nil
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(data, &meta); err != nil {
		return nil
	}

	summary := &templates.MessageSummary{
		UID:      hit.uid,
		Mailbox:  hit.mailbox,
		MailGUID: hit.guid,
		From:     meta.From,
		Subject:  meta.Subject,
		Date:     time.Unix(meta.ReceivedAt, 0),
	}
	if summary.Subject == "" {
		summary.Subject = i18n.T(locale, "quarantine.noSubject")
	}
	if hit.msg != nil {
		summary.Seen = hit.msg.Flags&store.FlagSeen != 0
		summary.Flagged = hit.msg.Flags&store.FlagFlagged != 0
		addTagDots(h.tags, userID, hit.msg, summary)
	}
	return summary
}
