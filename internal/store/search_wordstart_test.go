package store

import (
	"fmt"
	"testing"
)

func TestSearchMatchesWordStarts(t *testing.T) {
	sm := newTestSearchManager(t)
	index := func(guid, subject, body string, tags ...string) {
		t.Helper()
		if err := sm.IndexMail("u1", guid, subject, "a@example.com", nil, body, 1, false, tags); err != nil {
			t.Fatalf("IndexMail: %v", err)
		}
	}
	index("A", "Lunch on Friday", "see you there")
	index("B", "Invoice 20261", "for the luncheon")
	index("C", "Lun", "nothing else")
	index("D", "Holiday", "überweisung", "luna")
	if err := sm.IndexContact("u1", "c1", "Lunette", "x@example.com", "", ""); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		query string
		want  []string
	}{
		{"lunch", []string{"A", "B"}},
		{"lu", []string{"A", "B", "C", "D"}},
		{"LUNc", []string{"A", "B"}},
		{"lunc fri", []string{"A"}},
		{"lunc hol", nil},
		{"subject:lun", []string{"A", "C"}},
		{"body:lun", []string{"B"}},
		{"202", []string{"B"}},
		{"über", []string{"D"}},
		{"l", nil},                              // too short
		{`"lunc"`, nil},                         // quotes: whole words
		{"lun -lunch", []string{"B", "C", "D"}}, // an exclusion is a whole word
		{"unch", nil},                           // not the middle of a word
		{"lunc of the fri", []string{"A"}},      // stop words are still skipped
		{"tags:lun", nil},
		{"lunc:", []string{"A", "B"}}, // the plain-word fallback
	} {
		got, err := sm.Search("u1", tt.query, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", tt.query, err)
		}
		if !sameGUIDs(got, tt.want) {
			t.Errorf("Search(%q) = %v, want %v", tt.query, resultGUIDs(got), tt.want)
		}
	}

	got, err := sm.Search("u1", "lun", 10)
	if err != nil || len(got) != 4 || got[0].GUID != "C" {
		t.Errorf("the whole word is not first: %v, %v", resultGUIDs(got), err)
	}
}

func TestSearchWordStartsAreBounded(t *testing.T) {
	sm := newTestSearchManager(t)
	body := ""
	for i := range wordStartTerms + 50 {
		body += fmt.Sprintf("zz%04d ", i)
	}
	add := func(guid, text string) {
		t.Helper()
		if err := sm.IndexMail("u1", guid, "", "", nil, text, 1, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	add("many", body)
	add("frequent1", "zzcommon")
	add("frequent2", "zzcommon")
	got, err := sm.Search("u1", "zz", 10)
	if err != nil || !sameGUIDs(got, []string{"many", "frequent1", "frequent2"}) {
		t.Errorf("Search = %v, %v; the most frequent words must be kept", resultGUIDs(got), err)
	}

	// Words past the limit still have to match, as whole words.
	q := "zzc zzc zzc zzc zzc zzc zzc zzc"
	if got, err := sm.Search("u1", q+" zzcommon", 10); err != nil || len(got) != 2 {
		t.Errorf("a whole word after the limit: %v, %v", resultGUIDs(got), err)
	}
	if got, err := sm.Search("u1", q+" zzcom", 10); err != nil || len(got) != 0 {
		t.Errorf("a partial word after the limit: %v, %v", resultGUIDs(got), err)
	}
}

func TestSearchAddressLimits(t *testing.T) {
	sm := newTestSearchManager(t)
	idx, release, err := sm.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	b := idx.NewBatch()
	for i := range addressTerms + 1 {
		if err := b.Index(fmt.Sprint("m", i), map[string]any{"subject": "hello", "from": fmt.Sprintf("user%d@example.com", i)}); err != nil {
			t.Fatal(err)
		}
	}
	err = idx.Batch(b)
	release()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		query string
		fails bool
	}{
		{"from:example.com", false},
		{"hello -from:example.com", true}, // never a list with excluded messages in it
		{"hello -from:user1@", false},
		{"from:a from:b to:c -to:d", false},
		{"from:a from:b to:c -to:d -to:e", true},
	} {
		if _, err := sm.Search("u1", tt.query, 10); (err != nil) != tt.fails {
			t.Errorf("Search(%q): err = %v, want an error: %v", tt.query, err, tt.fails)
		}
	}
}

func TestContainsAtWordStart(t *testing.T) {
	for _, tt := range []struct {
		s, text string
		want    bool
	}{
		{"ann <a@b.example>", "ann", true},
		{"joanna", "ann", false},
		{"joanna ann", "ann", true},
		{"a@b.example", "@b", true},
		{"über alles", "alles", true},
		{"jürgen", "rgen", false},
		{"", "a", false},
	} {
		if got := containsAtWordStart(tt.s, tt.text); got != tt.want {
			t.Errorf("containsAtWordStart(%q, %q) = %v", tt.s, tt.text, got)
		}
	}
}
