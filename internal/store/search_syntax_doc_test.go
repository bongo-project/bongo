package store

import "testing"

// TestSearchSyntaxAsDocumented pins the claims made in docs/searching-mail.md
// that no other test covers: field prefixes, matching of from and to,
// tag names in a bare-word search, and the loss of exclusions when a query
// falls back to plain words.
func TestSearchSyntaxAsDocumented(t *testing.T) {
	sm := newTestSearchManager(t)
	index := func(guid, subject, from, body string, tags []string, to ...string) {
		t.Helper()
		if err := sm.IndexMail("u1", guid, subject, from, to, body, 1, false, tags); err != nil {
			t.Fatalf("IndexMail: %v", err)
		}
	}
	index("A", "Quarterly report", "Alice <alice@example.com>", "figures attached", []string{"work"})
	index("B", "Lunch", "bob@example.com", "the report is late", nil)
	index("C", "Domain report", "carol@example.com", "nothing", nil)
	index("D", "Memo", "dave@example.com", "report then domain", nil)
	index("E", "Status", "eve@example.com", "weekly", []string{"urgent"}, "team@example.com")
	index("F", "Report", "frank@example.com", "about the domain", nil)

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"tag matches", `tags:work`, []string{"A"}},
		{"partial tag does not match", `tags:wor`, nil},
		{"body field finds body only", `body:report`, []string{"B", "D"}},
		{"subject field finds subject only", `subject:report`, []string{"A", "C", "F"}},
		{"a word after a field searches anywhere", `subject:report domain`, []string{"C", "F"}},
		{"a bare word matches a tag name", `urgent`, []string{"E"}},
		{"to matches the whole recipient", `to:team@example.com`, []string{"E"}},
		{"to matches the start of a word", `to:team`, []string{"E"}},
		{"to matches a domain", `to:@example.com`, []string{"E"}},
		{"to does not match inside a word", `to:eam`, nil},
		{"from with display name", `from:"Alice <alice@example.com>"`, []string{"A"}},
		{"bare address finds a named sender", `from:alice@example.com`, []string{"A"}},
		{"part of a name", `from:ali`, []string{"A"}},
		{"an unknown sender is not skipped", `from:zoe report`, nil},
		{"sender and word", `from:alice report`, []string{"A"}},
		{"excluded sender", `report -from:alice`, []string{"B", "C", "D", "F"}},
		{"bare address matches a bare From", `from:bob@example.com`, []string{"B"}},
		{"from ignores case", `from:Bob@Example.com`, []string{"B"}},
		{"unparseable query loses the exclusion", `report -domain:`, []string{"C", "D", "F"}},
		{"parseable query keeps the exclusion", `report -domain`, []string{"A", "B"}},
		{"only an exclusion returns everything without the word", `-domain`, []string{"A", "B", "E"}},
		{"negated group excludes both words in any order", `report -"domain report"`, []string{"A", "B"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sm.Search("u1", tt.query, 10)
			if err != nil {
				t.Fatalf("Search(%q): %v", tt.query, err)
			}
			if !sameGUIDs(got, tt.want) {
				t.Errorf("Search(%q) = %v, want %v", tt.query, resultGUIDs(got), tt.want)
			}
		})
	}
}
