package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/blevesearch/bleve/v2/mapping"
	"github.com/blevesearch/bleve/v2/search"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/blevesearch/bleve/v2/search/searcher"
	index "github.com/blevesearch/bleve_index_api"
)

const (
	// wordStartMin is the shortest text that finds the words it starts.
	wordStartMin = 2
	// wordStartTerms bounds the different words one typed word stands for. Each
	// holds memory in every index segment while the search runs, and a short
	// start in a large mailbox has thousands. The most frequent ones are kept.
	wordStartTerms = 500
	// wordStartWords bounds how many words of one search may be the start of a
	// longer word; the ones after it match whole words only.
	wordStartWords = 8
	// addressTerms bounds the different addresses one from: or to: stands for,
	// and addressClauses how many of those a search may have. 5,000 addresses
	// take about 50 MB while the search runs.
	addressTerms   = 5000
	addressClauses = 4
	// wholeWordBoost ranks a message with the whole word above one with a
	// longer word.
	wholeWordBoost = 3
)

// wordStartQuery is one typed word: it matches the word itself and every word
// that starts with it. Text that analyses to no word (a stop word) or to
// several (an address) is left to the match query it wraps.
type wordStartQuery struct {
	*query.MatchQuery
}

// Searcher implements query.Query.
func (q *wordStartQuery) Searcher(ctx context.Context, r index.IndexReader, m mapping.IndexMapping, options search.SearcherOptions) (search.Searcher, error) {
	field := q.FieldVal
	if field == "" {
		field = m.DefaultSearchField()
	}
	analyzer := m.AnalyzerNamed(m.AnalyzerNameForPath(field))
	if analyzer == nil {
		return q.MatchQuery.Searcher(ctx, r, m, options)
	}
	tokens := analyzer.Analyze([]byte(q.Match))
	if len(tokens) != 1 || utf8.RuneCount(tokens[0].Term) < wordStartMin {
		return q.MatchQuery.Searcher(ctx, r, m, options)
	}
	word := string(tokens[0].Term)
	dict, err := r.FieldDictPrefix(field, []byte(word))
	if err != nil {
		return nil, fmt.Errorf("reading the words of the index: %w", err)
	}
	longer, err := indexedTerms(dict, wordStartTerms, func(term string) bool { return term != word })
	if err != nil {
		return nil, err
	}
	whole := query.NewTermQuery(word)
	whole.SetField(field)
	whole.SetBoost(wholeWordBoost)
	if len(longer) == 0 {
		return whole.Searcher(ctx, r, m, options)
	}
	a, err := whole.Searcher(ctx, r, m, options)
	if err != nil {
		return nil, err
	}
	b, err := searcher.NewMultiTermSearcher(ctx, r, longer, field, 1, options, false)
	if err != nil {
		_ = a.Close()
		return nil, err
	}
	s, err := searcher.NewDisjunctionSearcher(ctx, r, []search.Searcher{a, b}, 1, options)
	if err != nil {
		_ = a.Close()
		_ = b.Close()
		return nil, err
	}
	return s, nil
}

// addressQuery matches a from: or to: value. The index holds the whole header
// value of each address as one term, so the text is looked for in the terms:
// in any case, at the start of a word ("ann" finds "Ann <a@b.example>" and not
// "Joanna").
type addressQuery struct {
	*query.MatchQuery
	// exclude is set for an excluded address. Too many matching addresses are an
	// error then: dropping some would leave in messages that were excluded.
	exclude bool
}

// Searcher implements query.Query.
func (q *addressQuery) Searcher(ctx context.Context, r index.IndexReader, _ mapping.IndexMapping, options search.SearcherOptions) (search.Searcher, error) {
	dict, err := r.FieldDict(q.FieldVal)
	if err != nil {
		return nil, fmt.Errorf("reading the addresses of the index: %w", err)
	}
	text := strings.ToLower(strings.TrimSpace(q.Match))
	terms, err := indexedTerms(dict, addressTerms+1, func(term string) bool {
		return text != "" && containsAtWordStart(strings.ToLower(term), text)
	})
	if err != nil {
		return nil, err
	}
	if len(terms) > addressTerms {
		if q.exclude {
			return nil, errors.New("the excluded address matches too many addresses")
		}
		terms = terms[:addressTerms]
	}
	if len(terms) == 0 {
		// Not a match-none searcher: a query string skips that one as a stop
		// word, and the other words would decide alone.
		return searcher.NewTermSearcher(ctx, r, q.Match, q.FieldVal, 1, options)
	}
	return searcher.NewMultiTermSearcher(ctx, r, terms, q.FieldVal, 1, options, false)
}

// containsAtWordStart reports whether s holds text where a word starts, or
// anywhere when text itself starts with a separator ("@example.com").
func containsAtWordStart(s, text string) bool {
	first, _ := utf8.DecodeRuneInString(text)
	for at := 0; ; {
		i := strings.Index(s[at:], text)
		if i < 0 {
			return false
		}
		at += i
		before, _ := utf8.DecodeLastRuneInString(s[:at])
		if at == 0 || !isWordRune(first) || !isWordRune(before) {
			return true
		}
		_, size := utf8.DecodeRuneInString(s[at:])
		at += size
	}
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// indexedTerms returns the terms of dict that keep accepts, at most limit of
// them, the most frequent first when there are more. It closes dict.
func indexedTerms(dict index.FieldDict, limit int, keep func(string) bool) (words []string, err error) {
	defer func() {
		if cerr := dict.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing the words of the index: %w", cerr)
		}
	}()
	type entry struct {
		term  string
		count uint64
	}
	var entries []entry
	for {
		e, err := dict.Next()
		if err != nil {
			return nil, fmt.Errorf("reading the words of the index: %w", err)
		}
		if e == nil {
			break
		}
		if keep(e.Term) {
			entries = append(entries, entry{e.Term, e.Count})
		}
	}
	if len(entries) > limit {
		slices.SortFunc(entries, func(a, b entry) int {
			return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(a.term, b.term))
		})
		entries = entries[:limit]
	}
	words = make([]string, len(entries))
	for i, e := range entries {
		words[i] = e.term
	}
	return words, nil
}

// matchWordStarts lets the required plain words of a parsed web search match
// the start of a word, and from: and to: a part of an address. Quoted text,
// excluded words, fuzzy words and tags: keep matching whole words.
func matchWordStarts(q query.Query) (query.Query, error) {
	b, ok := q.(*query.BooleanQuery)
	if !ok || b == nil {
		return q, nil
	}
	left, addresses := wordStartWords, 0
	switch must := b.Must.(type) {
	case *query.ConjunctionQuery:
		wordStarts(must.Conjuncts, &left, &addresses, false)
	case *query.DisjunctionQuery:
		wordStarts(must.Disjuncts, &left, &addresses, false)
	}
	if not, ok := b.MustNot.(*query.DisjunctionQuery); ok && not != nil {
		none := 0
		wordStarts(not.Disjuncts, &none, &addresses, true)
	}
	if addresses > addressClauses {
		return nil, fmt.Errorf("more than %d addresses in one search", addressClauses)
	}
	return q, nil
}

func wordStarts(clauses []query.Query, left, addresses *int, exclude bool) {
	for i, c := range clauses {
		switch v := c.(type) {
		case *query.MatchQuery:
			if v.Fuzziness != 0 {
				continue
			}
			switch v.FieldVal {
			case "from", "to":
				clauses[i] = &addressQuery{v, exclude}
				*addresses++
			case "", "subject", "body":
				if *left > 0 && v.Operator == query.MatchQueryOperatorOr {
					clauses[i] = &wordStartQuery{v}
					*left--
				}
			}
		case *query.DisjunctionQuery:
			// A number parses to "this word or this value".
			wordStarts(v.Disjuncts, left, addresses, exclude)
		}
	}
}
