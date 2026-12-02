package imap

import (
	"reflect"
	"sort"
	"testing"

	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/emersion/go-imap/v2"

	"github.com/bongo-project/bongo/internal/store"
)

func textTestIndex(t *testing.T) *store.SearchManager {
	t.Helper()
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	for _, m := range []struct{ guid, subject, from, body string }{
		{"A", "Report Domain: nectvia.work", "a@example.test", "plain"},
		{"B", "Your password resets", "b@example.test", "a report about something"},
		{"C", "Weekly report", "c@example.test", "plain"},
		{"D", "Other", "d@example.test", "domain ... report"},
	} {
		if err := sm.IndexMail("u1", m.guid, m.subject, m.from, []string{"to@example.test"}, m.body, 1, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	return sm
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestSearchBleveTextIsNotQuerySyntax(t *testing.T) {
	sm := textTestIndex(t)
	tests := []struct {
		name string
		text []string
		want []string // nil means only "no error" is asserted
	}{
		// D is returned because TEXT is an all-words match across subject or body.
		{"colon", []string{"Report Domain:"}, []string{"A", "D"}},
		{"minus is literal", []string{"report -domain"}, []string{"A", "D"}},
		{"dotted token", []string{"nectvia.work"}, []string{"A"}},
		{"from exact", []string{"c@example.test"}, []string{"C"}},
		{"to exact", []string{"to@example.test"}, []string{"A", "B", "C", "D"}},
		{"two arguments are ANDed", []string{"report", "domain"}, []string{"A", "D"}},
		{"two arguments disjoint", []string{"weekly", "domain"}, []string{}},
		{"empty matches all", []string{""}, []string{"A", "B", "C", "D"}},
		{"field prefix", []string{"subject:report"}, nil},
		{"plus", []string{"+report"}, nil},
		{"double colon", []string{"a:b:"}, nil},
		{"unbalanced quote", []string{`"unbalanced`}, nil},
		{"boost", []string{"report^2"}, nil},
		{"fuzzy", []string{"report~"}, nil},
		{"parens", []string{"(report)"}, nil},
		{"star", []string{"*"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := searchBleve(sm, "u1", &imap.SearchCriteria{Text: tt.text})
			if err != nil {
				t.Fatalf("searchBleve: %v", err)
			}
			if tt.want == nil {
				return
			}
			g := sortedKeys(got)
			if len(g) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(g, tt.want) {
				t.Errorf("got %v, want %v", g, tt.want)
			}
		})
	}
}

func TestSearchBleveNotText(t *testing.T) {
	sm := textTestIndex(t)
	got, err := searchBleve(sm, "u1", &imap.SearchCriteria{
		Not: []imap.SearchCriteria{{Text: []string{"nectvia.work"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if g := sortedKeys(got); !reflect.DeepEqual(g, []string{"B", "C", "D"}) {
		t.Errorf("NOT TEXT matched %v, want B C D", g)
	}
}

func containsQueryString(q query.Query) bool {
	switch v := q.(type) {
	case *query.QueryStringQuery:
		return true
	case *query.BooleanQuery:
		for _, sub := range []query.Query{v.Must, v.Should, v.MustNot} {
			if sub != nil && containsQueryString(sub) {
				return true
			}
		}
	case *query.ConjunctionQuery:
		for _, sub := range v.Conjuncts {
			if containsQueryString(sub) {
				return true
			}
		}
	case *query.DisjunctionQuery:
		for _, sub := range v.Disjuncts {
			if containsQueryString(sub) {
				return true
			}
		}
	}
	return false
}

func TestBuildBleveQueryTextShape(t *testing.T) {
	q := buildBleveQuery(&imap.SearchCriteria{Text: []string{"a:b"}})
	if _, ok := q.(*query.DisjunctionQuery); !ok {
		t.Fatalf("TEXT built %T, want *query.DisjunctionQuery", q)
	}
	for _, c := range []*imap.SearchCriteria{
		{Text: []string{"a:b"}},
		{Text: []string{"a", "b"}},
		{Not: []imap.SearchCriteria{{Text: []string{"x:y"}}}},
		{Or: [][2]imap.SearchCriteria{{{Text: []string{"x:y"}}, {Text: []string{"z"}}}}},
	} {
		if containsQueryString(buildBleveQuery(c)) {
			t.Errorf("query for %+v contains a QueryStringQuery", c)
		}
	}
}
