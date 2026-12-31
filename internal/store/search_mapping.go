package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/mapping"
	"github.com/blevesearch/bleve/v2/search/query"
)

// MailIndexMappingVersion is the version of the per-user Bleve mapping.
//
// Version 1 (no file) stored every field and kept term vectors. Version 2
// stores nothing but the contact and event fields display paths read, keeps no
// term vectors and no doc values. An existing index keeps the mapping it was
// created with, so a change needs the indexes rebuilt: bump this when the
// mapping changes in a way an old index cannot answer for. Version 3 has the
// mapping of version 2: it rebuilds every index once, because IMAP flag and
// keyword changes before v0.23.4 removed the message text from the index.
const MailIndexMappingVersion = 3

// MailIndexMappingVersionFile is the file, in the search directory, holding
// the mapping version the per-user indexes were built with. It is a file and
// not a Pebble key because the indexes are per node: a key would travel in
// snapshots to nodes whose indexes it says nothing about.
const MailIndexMappingVersionFile = "users-mapping-version"

// writeMailIndexMappingVersion records the current mapping version through a
// temporary file, fsync and rename, then syncs the directory, so a crash
// leaves either the old file or a whole new one.
func writeMailIndexMappingVersion(searchDir string) error {
	tmp, err := os.CreateTemp(searchDir, "."+MailIndexMappingVersionFile+"-*")
	if err != nil {
		return fmt.Errorf("creating search mapping version file: %w", err)
	}
	name := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := tmp.WriteString(strconv.Itoa(MailIndexMappingVersion) + "\n"); err != nil {
		return fail(fmt.Errorf("writing search mapping version file: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("syncing search mapping version file: %w", err))
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("closing search mapping version file: %w", err)
	}
	if err := os.Rename(name, filepath.Join(searchDir, MailIndexMappingVersionFile)); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("placing search mapping version file: %w", err)
	}
	return syncSearchDir(searchDir)
}

func syncSearchDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- the operator's data directory
	if err != nil {
		return fmt.Errorf("opening %s to sync: %w", dir, err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("syncing %s: %w", dir, err)
	}
	return d.Close()
}

// readMailIndexMappingVersion returns the recorded version, 0 when there is no
// usable file.
func readMailIndexMappingVersion(searchDir string) int {
	data, err := os.ReadFile(filepath.Join(searchDir, MailIndexMappingVersionFile)) // #nosec G304 -- fixed name in the operator's data directory
	if err != nil {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// initMappingVersion writes the current version when this is a fresh install:
// no version file and no index directory. A directory holding indexes and no
// file is a version 1 install and stays stale until a rebuild marks it.
func (sm *SearchManager) initMappingVersion() error {
	if readMailIndexMappingVersion(sm.dataDir) != 0 {
		return nil
	}
	entries, err := os.ReadDir(sm.usersDir)
	if err != nil {
		return fmt.Errorf("listing search users directory: %w", err)
	}
	if len(entries) > 0 {
		return nil
	}
	return writeMailIndexMappingVersion(sm.dataDir)
}

// MappingVersion returns the recorded mapping version of the per-user indexes,
// 0 when none is recorded.
func (sm *SearchManager) MappingVersion() int {
	return readMailIndexMappingVersion(sm.dataDir)
}

// MappingStale reports whether the per-user indexes were built with an older
// mapping than this binary's.
func (sm *SearchManager) MappingStale() bool {
	return readMailIndexMappingVersion(sm.dataDir) != MailIndexMappingVersion
}

// MarkMappingCurrent records that the per-user indexes match the current
// mapping. Call it only after a complete rebuild.
func (sm *SearchManager) MarkMappingCurrent() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return writeMailIndexMappingVersion(sm.dataDir)
}

// ResetUserIndexes discards every per-user index so a rebuild recreates them
// with the current mapping. It waits for pinned indexes as DeleteUser does,
// closes everything open and holds the manager lock while the directory is
// replaced, so nobody reopens an old index in between. Nothing is served from
// the old indexes afterwards and the GAL index is untouched. It does not mark
// the mapping current.
func (sm *SearchManager) ResetUserIndexes() error {
	sm.dropQueuedMail("")
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for {
		pinned := false
		for elem := sm.lruList.Front(); elem != nil; elem = elem.Next() {
			if elem.Value.(*searchEntry).refs > 0 {
				pinned = true
				break
			}
		}
		if !pinned {
			break
		}
		sm.cond.Wait()
	}

	var errs []error
	for sm.lruList.Len() > 0 {
		entry := sm.lruList.Back().Value.(*searchEntry)
		if err := sm.removeLocked(entry); err != nil {
			errs = append(errs, fmt.Errorf("closing search index %q: %w", entry.userID, err))
		}
	}
	sm.cond.Broadcast()

	stale := filepath.Join(sm.dataDir, "users.stale")
	if err := os.RemoveAll(stale); err != nil {
		return fmt.Errorf("removing leftover %s: %w", stale, err)
	}
	if err := os.Rename(sm.usersDir, stale); err != nil {
		return fmt.Errorf("moving aside search users directory: %w", err)
	}
	if err := os.MkdirAll(sm.usersDir, 0o750); err != nil {
		return fmt.Errorf("recreating search users directory: %w", err)
	}
	if err := os.RemoveAll(stale); err != nil {
		return fmt.Errorf("removing old search indexes: %w", err)
	}
	return errors.Join(errs...)
}

// unstored turns off everything on a field mapping that only a display, sort,
// facet or phrase path would need: the stored value, doc values and term
// vectors. Index and IncludeInAll are left alone, so what is matched, and what
// `_all` holds, does not change.
func unstored(fm *mapping.FieldMapping) *mapping.FieldMapping {
	fm.Store = false
	fm.DocValues = false
	fm.IncludeTermVectors = false
	return fm
}

// withoutPhrases rewrites every user-text query in q so it needs no term
// vectors. A query string is parsed, and each phrase in it becomes a match of
// all its words (same field, same analyzer, AND), so a phrase finds every
// message it found before and may also find one holding the words apart or in
// another order. A negated phrase therefore excludes more than it did.
//
// The tree is rewritten in place where it is a compound query, so unexported
// state such as the query-string mode survives.
func withoutPhrases(q query.Query) (query.Query, error) {
	switch v := q.(type) {
	case nil:
		return nil, nil
	case *query.QueryStringQuery:
		parsed, err := v.Parse()
		if err != nil {
			return nil, fmt.Errorf("parsing query string: %w", err)
		}
		return withoutPhrases(parsed)
	case *query.MatchPhraseQuery:
		m := query.NewMatchQuery(v.MatchPhrase)
		m.FieldVal = v.FieldVal
		m.Analyzer = v.Analyzer
		m.Fuzziness = v.Fuzziness
		m.BoostVal = v.BoostVal
		m.Operator = query.MatchQueryOperatorAnd
		return m, nil
	case *query.PhraseQuery:
		m := query.NewMatchQuery(strings.Join(v.Terms, " "))
		m.FieldVal = v.FieldVal
		m.Fuzziness = v.Fuzziness
		m.BoostVal = v.BoostVal
		m.Operator = query.MatchQueryOperatorAnd
		return m, nil
	case *query.MultiPhraseQuery:
		parts := make([]query.Query, 0, len(v.Terms))
		for _, alts := range v.Terms {
			ds := make([]query.Query, 0, len(alts))
			for _, term := range alts {
				m := query.NewMatchQuery(term)
				m.FieldVal = v.FieldVal
				ds = append(ds, m)
			}
			parts = append(parts, query.NewDisjunctionQuery(ds))
		}
		c := query.NewConjunctionQuery(parts)
		c.BoostVal = v.BoostVal
		return c, nil
	case *query.BooleanQuery:
		for _, child := range []*query.Query{&v.Must, &v.Should, &v.MustNot, &v.Filter} {
			if *child == nil {
				continue
			}
			rewritten, err := withoutPhrases(*child)
			if err != nil {
				return nil, err
			}
			*child = rewritten
		}
		return v, nil
	case *query.ConjunctionQuery:
		return v, rewriteChildren(v.Conjuncts)
	case *query.DisjunctionQuery:
		return v, rewriteChildren(v.Disjuncts)
	default:
		return q, nil
	}
}

// requireEveryWord turns the top-level optional clauses of a parsed query
// string (every bare term and phrase) into required ones, so a message must
// hold all the words typed. A query string has no grouping, so the top-level
// Should is the only one there is; `-word` stays in MustNot.
//
// It uses AddMust on the parsed boolean and mutates in place: the conjunction
// then keeps the query-string mode that lets it skip a stop word, which
// analyses to no tokens, instead of matching nothing. Any other query is
// returned unchanged.
func requireEveryWord(q query.Query) query.Query {
	v, ok := q.(*query.BooleanQuery)
	if !ok || v == nil {
		return q
	}
	d, ok := v.Should.(*query.DisjunctionQuery)
	if !ok || d == nil || len(d.Disjuncts) == 0 {
		return q
	}
	v.AddMust(d.Disjuncts...)
	v.Should = nil
	return v
}

// syntaxRunes are the characters that mean something to the query-string
// parser, plus the comparison and operator characters that make it fail when
// they stand alone. The fallback replaces each with a space.
const syntaxRunes = ":+-\"()^~*?\\{}[]/><=!&|"

// PlainSearchWords splits text into lower-case words after replacing every
// query-syntax character with a space. It keeps dots, at signs, underscores
// and all letters and digits, so an address, a host name and CJK text survive.
// It returns nothing for text with no searchable character.
func PlainSearchWords(text string) []string {
	text = strings.Map(func(r rune) rune {
		if strings.ContainsRune(syntaxRunes, r) {
			return ' '
		}
		return r
	}, text)
	words := strings.Fields(text)
	for i, w := range words {
		words[i] = strings.ToLower(w)
	}
	return words
}

// mailSearchQuery parses a web mail search and applies the rules every mail
// search shares: phrases need no term vectors (withoutPhrases), every word is
// required (requireEveryWord) and may be the start of one (matchWordStarts). Text the query-string parser rejects is
// retried once as its plain words, so a stray colon or quote is not an error;
// nothing searchable left is a query that matches nothing.
func mailSearchQuery(text string) (query.Query, error) {
	q, err := withoutPhrases(bleve.NewQueryStringQuery(text))
	if err != nil {
		words := strings.Join(PlainSearchWords(text), " ")
		if words == "" {
			return query.NewMatchNoneQuery(), nil
		}
		q, err = withoutPhrases(bleve.NewQueryStringQuery(words))
		if err != nil {
			return nil, fmt.Errorf("mail search query: %w", err)
		}
	}
	return matchWordStarts(requireEveryWord(q))
}

func rewriteChildren(children []query.Query) error {
	for i, c := range children {
		rewritten, err := withoutPhrases(c)
		if err != nil {
			return err
		}
		children[i] = rewritten
	}
	return nil
}

// IndexContact indexes a contact, with the same document as
// SearchManager.IndexContact.
func (b *BorrowedMailIndex) IndexContact(guid, displayName, email, phone, company string) error {
	return b.idx.Index("contact:"+guid, ContactDocument{
		DisplayName: displayName,
		Email:       email,
		Phone:       phone,
		Company:     company,
	})
}

// IndexEvent indexes a calendar event, with the same document as
// SearchManager.IndexEvent.
func (b *BorrowedMailIndex) IndexEvent(guid, title, description, location string, startTime, endTime int64) error {
	return b.idx.Index("event:"+guid, EventDocument{
		Title:       title,
		Description: description,
		Location:    location,
		StartTime:   startTime,
		EndTime:     endTime,
	})
}
