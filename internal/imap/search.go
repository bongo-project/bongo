package imap

import (
	"fmt"
	"strings"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/emersion/go-imap/v2"

	"github.com/bongo-project/bongo/internal/mimesafe"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// hasTextCriteria returns true if the search criteria contains any text-based
// criteria that should be handled by Bleve (header, body, text, date range).
func hasTextCriteria(criteria *imap.SearchCriteria) bool {
	if len(criteria.Header) > 0 || len(criteria.Body) > 0 || len(criteria.Text) > 0 {
		return true
	}
	if !criteria.Since.IsZero() || !criteria.Before.IsZero() {
		return true
	}
	for _, notCrit := range criteria.Not {
		if hasTextCriteria(&notCrit) {
			return true
		}
	}
	for _, orPair := range criteria.Or {
		if hasTextCriteria(&orPair[0]) || hasTextCriteria(&orPair[1]) {
			return true
		}
	}
	return false
}

// indexedHeader reports whether the search index holds this header.
func indexedHeader(key string) bool {
	switch strings.ToLower(key) {
	case "subject", "from", "to", "cc", "bcc":
		return true
	}
	return false
}

// splitUnindexedHeaders takes the header conditions the index cannot answer out
// of criteria. nested means that one of them sits inside a NOT or an OR, where
// it cannot be taken out: the whole criteria must be checked message by message.
func splitUnindexedHeaders(criteria *imap.SearchCriteria) (indexed *imap.SearchCriteria, headers []imap.SearchCriteriaHeaderField, nested bool) {
	rest := *criteria
	rest.Header = nil
	for _, h := range criteria.Header {
		if indexedHeader(h.Key) {
			rest.Header = append(rest.Header, h)
		} else {
			headers = append(headers, h)
		}
	}
	unindexed := func(c *imap.SearchCriteria) bool {
		_, hs, deeper := splitUnindexedHeaders(c)
		return len(hs) > 0 || deeper
	}
	for i := range criteria.Not {
		nested = nested || unindexed(&criteria.Not[i])
	}
	for i := range criteria.Or {
		nested = nested || unindexed(&criteria.Or[i][0]) || unindexed(&criteria.Or[i][1])
	}
	return &rest, headers, nested
}

// headerHas reports whether one of the values of a header contains text,
// ignoring case. An empty text matches any message that has the header.
func headerHas(values []string, text string) bool {
	text = strings.ToLower(text)
	for _, v := range values {
		if strings.Contains(strings.ToLower(v), text) {
			return true
		}
	}
	return false
}

// matchesHeaders reports whether a stored message has every header condition,
// each compared with that header only.
func (s *session) matchesHeaders(msg *bongov1.MailboxMessage, headers []imap.SearchCriteriaHeaderField) bool {
	owner, _ := s.sel()
	meta, err := s.loadMailMeta(owner, msg.MailGuid)
	if err != nil {
		return false
	}
	var rest []imap.SearchCriteriaHeaderField
	for _, h := range headers {
		if !strings.EqualFold(h.Key, "Message-Id") || meta.MessageId == "" {
			rest = append(rest, h)
		} else if !headerHas([]string{meta.MessageId}, h.Value) {
			return false
		}
	}
	if len(rest) == 0 {
		return true
	}
	release, err := s.holdMessage(meta.GetRawMessage().GetSize(), false)
	if err != nil {
		return false
	}
	defer release()
	raw, err := s.loadRawMessage(meta)
	if err != nil || raw == nil {
		return false
	}
	return rawHasHeaders(raw, rest)
}

func rawHasHeaders(raw []byte, headers []imap.SearchCriteriaHeaderField) bool {
	env, err := mimesafe.ReadHeaderEnvelope(raw)
	if err != nil {
		return false
	}
	for _, h := range headers {
		if !headerHas(env.GetHeaderValues(h.Key), h.Value) {
			return false
		}
	}
	return true
}

// textQuery builds the query for one TEXT argument. The argument is plain
// text, never query syntax: every word of it must appear in the subject or in
// the body (the field's own analyser applies), or the whole argument must equal
// the stored From or To value. An empty argument matches every message, as
// RFC 3501 requires; an argument that analyses to no words matches nothing in
// subject or body.
func textQuery(arg string) query.Query {
	if strings.TrimSpace(arg) == "" {
		return bleve.NewMatchAllQuery()
	}
	subject := bleve.NewMatchQuery(arg)
	subject.SetField("subject")
	subject.SetOperator(query.MatchQueryOperatorAnd)
	body := bleve.NewMatchQuery(arg)
	body.SetField("body")
	body.SetOperator(query.MatchQueryOperatorAnd)
	from := bleve.NewMatchQuery(arg)
	from.SetField("from")
	to := bleve.NewMatchQuery(arg)
	to.SetField("to")
	return bleve.NewDisjunctionQuery(subject, body, from, to)
}

// buildBleveQuery translates IMAP search criteria into a Bleve query.
// Flag-based criteria are NOT included; they must be applied as a post-filter.
func buildBleveQuery(criteria *imap.SearchCriteria) query.Query {
	var must []query.Query

	// Header field searches.
	for _, h := range criteria.Header {
		field := strings.ToLower(h.Key)
		value := h.Value

		switch field {
		case "subject":
			q := bleve.NewMatchQuery(value)
			q.SetField("subject")
			must = append(must, q)
		case "from":
			q := bleve.NewMatchQuery(value)
			q.SetField("from")
			must = append(must, q)
		case "to", "cc", "bcc":
			q := bleve.NewMatchQuery(value)
			q.SetField("to")
			must = append(must, q)
		default:
			// Not in the index: Search reads the header itself
			// (splitUnindexedHeaders), and nothing else may match for it.
			must = append(must, bleve.NewMatchNoneQuery())
		}
	}

	// Body text search.
	for _, body := range criteria.Body {
		q := bleve.NewMatchQuery(body)
		q.SetField("body")
		must = append(must, q)
	}

	// Full text search (all fields).
	for _, text := range criteria.Text {
		must = append(must, textQuery(text))
	}

	// Date range filters.
	if !criteria.Since.IsZero() || !criteria.Before.IsZero() {
		var minDate, maxDate *float64
		if !criteria.Since.IsZero() {
			v := float64(criteria.Since.Unix())
			minDate = &v
		}
		if !criteria.Before.IsZero() {
			v := float64(criteria.Before.Unix())
			maxDate = &v
		}
		inclusive := true
		q := query.NewNumericRangeInclusiveQuery(minDate, maxDate, &inclusive, &inclusive)
		q.SetField("date")
		must = append(must, q)
	}

	// NOT criteria: each sub-criteria becomes a must_not clause.
	var mustNot []query.Query
	for _, notCrit := range criteria.Not {
		sub := buildBleveQuery(&notCrit)
		if sub != nil {
			mustNot = append(mustNot, sub)
		}
	}

	// OR criteria: each pair becomes a disjunction.
	for _, orPair := range criteria.Or {
		left := buildBleveQuery(&orPair[0])
		right := buildBleveQuery(&orPair[1])
		if left != nil && right != nil {
			dis := bleve.NewDisjunctionQuery(left, right)
			must = append(must, dis)
		} else if left != nil {
			must = append(must, left)
		} else if right != nil {
			must = append(must, right)
		}
	}

	if len(must) == 0 && len(mustNot) == 0 {
		return nil
	}

	if len(must) == 0 && len(mustNot) > 0 {
		// Must not without must: match all, then exclude.
		boolQ := bleve.NewBooleanQuery()
		boolQ.AddMust(bleve.NewMatchAllQuery())
		for _, q := range mustNot {
			boolQ.AddMustNot(q)
		}
		return boolQ
	}

	if len(must) == 1 && len(mustNot) == 0 {
		return must[0]
	}

	boolQ := bleve.NewBooleanQuery()
	for _, q := range must {
		boolQ.AddMust(q)
	}
	for _, q := range mustNot {
		boolQ.AddMustNot(q)
	}
	return boolQ
}

// searchBleve performs a Bleve search and returns the set of matching mail GUIDs.
func searchBleve(search *store.SearchManager, userID string, criteria *imap.SearchCriteria) (map[string]struct{}, error) {
	q := buildBleveQuery(criteria)
	if q == nil {
		return nil, fmt.Errorf("no text criteria to search")
	}

	req := bleve.NewSearchRequestOptions(q, 10000, 0, false)
	result, err := search.SearchWithRequest(userID, req)
	if err != nil {
		return nil, fmt.Errorf("bleve search: %w", err)
	}

	guids := make(map[string]struct{}, len(result.Hits))
	for _, hit := range result.Hits {
		guids[hit.ID] = struct{}{}
	}
	return guids, nil
}

// matchesFlagCriteria checks flag and date criteria that are NOT handled by Bleve.
func matchesFlagCriteria(flags uint32, internalDate int64, criteria *imap.SearchCriteria) bool {
	for _, flag := range criteria.Flag {
		if !hasFlag(flags, flag) {
			return false
		}
	}
	for _, flag := range criteria.NotFlag {
		if hasFlag(flags, flag) {
			return false
		}
	}

	// Date filters (also check here for messages not in Bleve).
	msgDate := time.Unix(internalDate, 0)
	if !criteria.Since.IsZero() && msgDate.Before(criteria.Since) {
		return false
	}
	if !criteria.Before.IsZero() && !msgDate.Before(criteria.Before) {
		return false
	}

	// Recurse into NOT criteria for flag-only parts. One with text in it was
	// decided by the caller; its flags alone say nothing about it.
	for _, notCrit := range criteria.Not {
		if !hasTextCriteria(&notCrit) && matchesFlagCriteria(flags, internalDate, &notCrit) {
			return false
		}
	}

	// OR criteria for flag-only parts.
	for _, orPair := range criteria.Or {
		if !matchesFlagCriteria(flags, internalDate, &orPair[0]) &&
			!matchesFlagCriteria(flags, internalDate, &orPair[1]) {
			return false
		}
	}

	return true
}
