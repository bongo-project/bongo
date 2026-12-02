package store

import (
	"testing"

	"github.com/blevesearch/bleve/v2"
)

// TestPhraseQueriesStillMatch pins that a quoted phrase still finds the message
// whose words it names, and still excludes one that lacks a word, now that no
// term vectors are kept: a phrase is served as all of its words.
func TestPhraseQueriesStillMatch(t *testing.T) {
	sm := newTestSearchManager(t)
	for _, m := range []struct{ guid, subject, body string }{
		{"hit", "Fox story", "the quick brown fox"},
		{"miss", "Other", "the quick red fox"},
		{"subj", "quick brown", "nothing"},
	} {
		if err := sm.IndexMail("u1", m.guid, m.subject, "a@b.test", nil, m.body, 100, false, nil); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"phrase", `"quick brown"`, []string{"hit", "subj"}},
		{"body phrase", `body:"quick brown"`, []string{"hit"}},
		{"subject phrase", `subject:"quick brown"`, []string{"subj"}},
		{"phrase and word are both required", `"quick brown" fox`, []string{"hit"}},
		{"required phrase and word", `+"quick brown" +fox`, []string{"hit"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sm.Search("u1", tt.query, 10)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if !sameGUIDs(got, tt.want) {
				t.Errorf("Search(%s) = %v, want %v", tt.query, got, tt.want)
			}
		})
	}

	t.Run("raw request with a query string", func(t *testing.T) {
		boolQ := bleve.NewBooleanQuery()
		boolQ.AddMust(bleve.NewQueryStringQuery(`"quick brown"`))
		req := bleve.NewSearchRequestOptions(boolQ, 10, 0, false)
		res, err := sm.SearchWithRequest("u1", req)
		if err != nil {
			t.Fatalf("SearchWithRequest: %v", err)
		}
		ids := map[string]bool{}
		for _, h := range res.Hits {
			ids[h.ID] = true
		}
		if !ids["hit"] || ids["miss"] || len(ids) != 2 {
			t.Errorf("hits = %v, want hit and subj only", ids)
		}
	})
}

func sameGUIDs(got []SearchResult, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	set := map[string]bool{}
	for _, g := range got {
		set[g.GUID] = true
	}
	for _, w := range want {
		if !set[w] {
			return false
		}
	}
	return true
}
