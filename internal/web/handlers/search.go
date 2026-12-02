package handlers

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

const searchResultsPerPage = 25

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

	var results []templates.SearchResult
	totalPages := 1

	if query != "" && h.search != nil {
		hits, err := h.search.Search(userID, query, 200)
		if err == nil {
			located := h.locateHits(userID, hits)
			total := len(located)
			totalPages = (total + searchResultsPerPage - 1) / searchResultsPerPage
			if totalPages < 1 {
				totalPages = 1
			}

			offset := (page - 1) * searchResultsPerPage
			end := offset + searchResultsPerPage
			if end > total {
				end = total
			}
			if offset < total {
				for _, hit := range located[offset:end] {
					result := h.buildSearchResult(userID, hit)
					if result != nil {
						results = append(results, *result)
					}
				}
			}
		}
	}

	mailboxInfos := LoadMailboxInfos(h.mailboxes, userID, "")
	sidebarTags := LoadSidebarTags(h.tags, userID, "")
	templ.Handler(templates.SearchPageFull(query, results, page, totalPages, mailboxInfos, sidebarTags, email)).ServeHTTP(w, r)
}

// locatedHit is a search hit together with the folder and uid it sits in.
type locatedHit struct {
	guid    string
	mailbox string
	uid     uint32
}

// locateHits keeps the hits that are in a folder of the user, in relevance
// order, each with its folder and uid. A guid in no folder (expunged) is
// dropped. A guid in several folders takes the first row ListGUIDMessages
// returns, which is a stable order. Without a locator, or on an error, there
// are no results: a hit is never given a guessed folder.
func (h *SearchHandler) locateHits(userID string, hits []store.SearchResult) []locatedHit {
	if h.locator == nil || len(hits) == 0 {
		return nil
	}
	guidSet := make(map[string]bool, len(hits))
	for _, hit := range hits {
		guidSet[hit.GUID] = true
	}
	msgs, names, _, err := h.locator.ListGUIDMessages(userID, guidSet, nil, nil, 0, maxMessagePageLimit)
	if err != nil {
		return nil
	}
	type where struct {
		mailbox string
		uid     uint32
	}
	at := make(map[string]where, len(msgs))
	for i, m := range msgs {
		if _, ok := at[m.MailGuid]; !ok {
			at[m.MailGuid] = where{names[i], m.Uid}
		}
	}
	located := make([]locatedHit, 0, len(hits))
	for _, hit := range hits {
		if w, ok := at[hit.GUID]; ok {
			located = append(located, locatedHit{hit.GUID, w.mailbox, w.uid})
		}
	}
	return located
}

func (h *SearchHandler) buildSearchResult(userID string, hit locatedHit) *templates.SearchResult {
	key := fmt.Sprintf("/user/%s/mail/%s", userID, hit.guid)
	data, err := h.pebble.Get([]byte(key))
	if err != nil {
		return nil
	}
	var meta bongov1.MailMeta
	if err := proto.Unmarshal(data, &meta); err != nil {
		return nil
	}

	return &templates.SearchResult{
		UID:     hit.uid,
		Mailbox: hit.mailbox,
		From:    meta.From,
		Subject: meta.Subject,
		Date:    time.Unix(meta.ReceivedAt, 0).Format("Jan 2, 2006"),
	}
}
