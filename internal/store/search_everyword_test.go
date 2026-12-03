package store

import (
	"testing"

	"github.com/blevesearch/bleve/v2/search/query"
)

func TestRequireEveryWord(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		must     int
		mustNot  int
		field0   string
		andMatch bool
	}{
		{name: "two words", query: `report domain`, must: 2},
		{name: "phrase", query: `"report domain"`, must: 1, andMatch: true},
		{name: "plus word", query: `+report`, must: 1},
		{name: "exclusion", query: `report -domain`, must: 1, mustNot: 1},
		{name: "field and word", query: `subject:report domain`, must: 2, field0: "subject"},
		{name: "field phrase", query: `subject:"Report Domain"`, must: 1, field0: "subject", andMatch: true},
		{name: "mixed", query: `+a b -c`, must: 2, mustNot: 1},
		{name: "only exclusion", query: `-domain`, must: 0, mustNot: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := mailSearchQuery(tt.query)
			if err != nil {
				t.Fatalf("mailSearchQuery: %v", err)
			}
			b, ok := q.(*query.BooleanQuery)
			if !ok {
				t.Fatalf("got %T, want *query.BooleanQuery", q)
			}
			if b.Should != nil {
				t.Errorf("Should = %v, want nil", b.Should)
			}
			var musts []query.Query
			if c, ok := b.Must.(*query.ConjunctionQuery); ok {
				musts = c.Conjuncts
			} else if b.Must != nil {
				t.Fatalf("Must is %T", b.Must)
			}
			if len(musts) != tt.must {
				t.Errorf("must = %d, want %d", len(musts), tt.must)
			}
			var mustNots int
			if d, ok := b.MustNot.(*query.DisjunctionQuery); ok {
				mustNots = len(d.Disjuncts)
			}
			if mustNots != tt.mustNot {
				t.Errorf("must-not = %d, want %d", mustNots, tt.mustNot)
			}
			if tt.field0 != "" {
				fq, ok := musts[0].(query.FieldableQuery)
				if !ok {
					t.Fatalf("first must is %T", musts[0])
				}
				if got := fq.Field(); got != tt.field0 {
					t.Errorf("field = %q, want %q", got, tt.field0)
				}
			}
			if tt.andMatch {
				m, ok := musts[0].(*query.MatchQuery)
				if !ok || m.Operator != query.MatchQueryOperatorAnd {
					t.Errorf("first must = %#v, want AND match", musts[0])
				}
			}
		})
	}

	t.Run("passes other queries through", func(t *testing.T) {
		if got := requireEveryWord(nil); got != nil {
			t.Errorf("nil: got %v", got)
		}
		m := query.NewMatchQuery("x")
		if got := requireEveryWord(m); got != query.Query(m) {
			t.Errorf("match query changed: %v", got)
		}
	})

	t.Run("unbalanced quote falls back to words", func(t *testing.T) {
		if _, err := mailSearchQuery(`"report domain`); err != nil {
			t.Errorf("want the fallback, got %v", err)
		}
	})
}

func TestSearchEveryWordMustMatch(t *testing.T) {
	sm := newTestSearchManager(t)
	index := func(user, guid, subject, body string) {
		t.Helper()
		if err := sm.IndexMail(user, guid, subject, "a@example.com", nil, body, 1, false, nil); err != nil {
			t.Fatalf("IndexMail: %v", err)
		}
	}
	index("u1", "A", "Report Domain: nectvia.work", "")
	index("u1", "B", "Your password resets", "a report about something")
	index("u1", "C", "Weekly report", "")
	index("u2", "A2", "", "Report Domain: nectvia.work")

	run := func(t *testing.T, user, q string, want []string) {
		t.Helper()
		got, err := sm.Search(user, q, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if !sameGUIDs(got, want) {
			t.Errorf("Search(%q) = %v, want %v", q, got, want)
		}
	}

	t.Run("without D", func(t *testing.T) {
		run(t, "u1", `Report Domain`, []string{"A"})
		run(t, "u1", `"Report Domain"`, []string{"A"})
		run(t, "u1", `subject:"Report Domain"`, []string{"A"})
		run(t, "u1", `report -domain`, []string{"B", "C"})
		run(t, "u1", `report of the domain`, []string{"A"})
		run(t, "u2", `subject:"Report Domain"`, nil)
	})

	// D holds both words in its body, so it matches the unfielded queries:
	// quotes group words, they do not demand an exact phrase.
	index("u1", "D", "Notes", "domain ... report")

	t.Run("with D", func(t *testing.T) {
		run(t, "u1", `Report Domain`, []string{"A", "D"})
		run(t, "u1", `"Report Domain"`, []string{"A", "D"})
		run(t, "u1", `subject:"Report Domain"`, []string{"A"})
		run(t, "u1", `report -domain`, []string{"B", "C"})
		run(t, "u1", `report of the domain`, []string{"A", "D"})
		plain, err := sm.Search("u1", `report`, 10)
		if err != nil {
			t.Fatal(err)
		}
		run(t, "u1", `+report`, resultGUIDs(plain))
	})
}

func resultGUIDs(rs []SearchResult) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.GUID)
	}
	return out
}
