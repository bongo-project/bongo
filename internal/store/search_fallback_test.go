package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/blevesearch/bleve/v2/search/query"
)

func TestPlainSearchWords(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"trailing colon", "Report Domain:", []string{"report", "domain"}},
		{"two colons", "a:b:", []string{"a", "b"}},
		{"only colons", ":::", nil},
		{"spaces", "   ", nil},
		{"unbalanced quote", `"Report Domain`, []string{"report", "domain"}},
		{"comparison", "a > b", []string{"a", "b"}},
		{"host and path", "nectvia.work/x", []string{"nectvia.work", "x"}},
		{"cjk", "日本語 検索", []string{"日本語", "検索"}},
		{"address", "Bob@Example.test", []string{"bob@example.test"}},
		{"lone operators", "- + * ?", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := PlainSearchWords(tt.in)
			if len(got) == 0 && len(tt.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("PlainSearchWords(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestMailSearchQueryFallback(t *testing.T) {
	inputs := []string{"Report Domain:", "a:b:", "-", "+", "a > b", "a = b", ">", "<=", `"unbalanced`, "Report of the Domain:"}
	for _, in := range inputs {
		if _, err := mailSearchQuery(in); err != nil {
			t.Errorf("mailSearchQuery(%q): %v", in, err)
		}
	}
	for _, in := range []string{":::", "   ", ""} {
		q, err := mailSearchQuery(in)
		if err != nil {
			t.Errorf("mailSearchQuery(%q): %v", in, err)
			continue
		}
		if _, ok := q.(*query.MatchNoneQuery); !ok {
			t.Errorf("mailSearchQuery(%q) = %T, want MatchNone", in, q)
		}
	}

	sm := newTestSearchManager(t)
	for guid, subject := range map[string]string{"A": "Report Domain: nectvia.work", "B": "Your password resets", "C": "Weekly report"} {
		if err := sm.IndexMail("u1", guid, subject, "a@example.com", nil, "", 1, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"Report Domain:", "Report of the Domain:", `"Report Domain`} {
		got, err := sm.Search("u1", q, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if !sameGUIDs(got, []string{"A"}) {
			t.Errorf("Search(%q) = %v, want [A]", q, got)
		}
	}
}

func TestSearchErrorClass(t *testing.T) {
	sm := newTestSearchManager(t)
	_, err := sm.Search("bad.user", "x", 10)
	var se *SearchError
	if !errors.As(err, &se) || se.Class != "index" {
		t.Fatalf("err = %v, want index SearchError", err)
	}
}
