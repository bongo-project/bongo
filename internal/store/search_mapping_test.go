package store

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/mapping"
	index "github.com/blevesearch/bleve_index_api"
)

// storedFieldNames returns the names of the stored fields of a document, read
// straight from the index rather than through a search.
func storedFieldNames(t *testing.T, sm *SearchManager, userID, id string) map[string]bool {
	t.Helper()
	idx, release, err := sm.acquire(userID, false)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer release()
	doc, err := idx.Document(id)
	if err != nil {
		t.Fatalf("Document(%q): %v", id, err)
	}
	names := map[string]bool{}
	if doc == nil {
		return names
	}
	doc.VisitFields(func(f index.Field) { names[f.Name()] = true })
	return names
}

// TestMailIndexStoresNoText pins that body and subject text is searchable but
// cannot be read back out of the index: display reads Pebble, so a stored copy
// is dead weight on disk.
func TestMailIndexStoresNoText(t *testing.T) {
	sm := newTestSearchManager(t)
	if err := sm.IndexMail("u1", "g1", "Lunch plans", "a@b.test", []string{"c@d.test"},
		"pumpernickel sandwiches", 100, true, []string{"work"}, 1.5); err != nil {
		t.Fatalf("IndexMail: %v", err)
	}

	for _, q := range []string{"pumpernickel", "lunch", "from:a@b.test", "tags:work"} {
		if got, err := sm.Search("u1", q, 10); err != nil || len(got) != 1 {
			t.Errorf("Search(%q) = %d hits, err %v; want 1", q, len(got), err)
		}
	}

	req := bleve.NewSearchRequestOptions(bleve.NewDocIDQuery([]string{"g1"}), 1, 0, false)
	req.Fields = []string{"*"}
	res, err := sm.SearchWithRequest("u1", req)
	if err != nil {
		t.Fatalf("SearchWithRequest: %v", err)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("hits = %d, want 1", len(res.Hits))
	}
	for name := range res.Hits[0].Fields {
		t.Errorf("search returned stored field %q; the mail index must store none", name)
	}

	for name := range storedFieldNames(t, sm, "u1", "g1") {
		t.Errorf("document holds stored field %q; the mail index must store none", name)
	}
}

// TestContactAndEventDisplayFieldsStayStored pins the fields display paths read.
func TestContactAndEventDisplayFieldsStayStored(t *testing.T) {
	sm := newTestSearchManager(t)
	if err := sm.IndexContact("u1", "c1", "Alice Example", "alice@example.test", "555", "Acme"); err != nil {
		t.Fatal(err)
	}
	if err := sm.IndexEvent("u1", "e1", "Planning meeting", "agenda text", "Room 4", 100, 200); err != nil {
		t.Fatal(err)
	}

	cs, err := sm.SearchContacts("u1", "alice", 10)
	if err != nil || len(cs) != 1 || cs[0].DisplayName != "Alice Example" || cs[0].Email != "alice@example.test" {
		t.Errorf("SearchContacts = %+v, err %v; want display name and email returned", cs, err)
	}
	es, err := sm.SearchEvents("u1", "planning", 10)
	if err != nil || len(es) != 1 || es[0].Title != "Planning meeting" {
		t.Errorf("SearchEvents = %+v, err %v; want title returned", es, err)
	}

	got := storedFieldNames(t, sm, "u1", "contact:c1")
	if got["phone"] || got["company"] {
		t.Errorf("contact stores phone or company: %v", got)
	}
	got = storedFieldNames(t, sm, "u1", "event:e1")
	if got["description"] || got["location"] {
		t.Errorf("event stores description or location: %v", got)
	}
}

func TestMailMappingVersion(t *testing.T) {
	versionFile := func(dir string) string {
		return filepath.Join(dir, "search", MailIndexMappingVersionFile)
	}
	seedIndexDir := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "search", "users", "u1"), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("fresh directory is current", func(t *testing.T) {
		dir := t.TempDir()
		sm, err := NewSearchManager(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		if sm.MappingStale() {
			t.Error("a fresh install must start with the current mapping")
		}
		if _, err := os.Stat(versionFile(dir)); err != nil {
			t.Errorf("version file not written: %v", err)
		}
	})

	t.Run("indexes without a version file are stale", func(t *testing.T) {
		dir := t.TempDir()
		seedIndexDir(t, dir)
		sm, err := NewSearchManager(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		if !sm.MappingStale() {
			t.Error("user indexes with no version file must be stale")
		}
		if _, err := os.Stat(versionFile(dir)); !os.IsNotExist(err) {
			t.Errorf("version file must not be written over existing indexes: %v", err)
		}
	})

	t.Run("an older version is stale", func(t *testing.T) {
		dir := t.TempDir()
		seedIndexDir(t, dir)
		if err := os.WriteFile(versionFile(dir), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sm, err := NewSearchManager(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		if !sm.MappingStale() {
			t.Error("version 1 must be stale")
		}
	})

	t.Run("reset empties the users directory and mark makes it current", func(t *testing.T) {
		dir := t.TempDir()
		seedIndexDir(t, dir)
		sm, err := NewSearchManager(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer sm.Close()
		if err := sm.IndexMail("u2", "g1", "s", "a@b.test", nil, "word", 1, false, nil); err != nil {
			t.Fatal(err)
		}
		// Index a document so the reset has an open index to close.
		if sm.OpenCount() != 1 {
			t.Fatalf("open count = %d, want 1 before reset", sm.OpenCount())
		}
		if err := sm.ResetUserIndexes(); err != nil {
			t.Fatalf("ResetUserIndexes: %v", err)
		}
		entries, err := os.ReadDir(filepath.Join(dir, "search"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() == "users.stale" {
				t.Error("users.stale left behind")
			}
		}
		users, err := os.ReadDir(filepath.Join(dir, "search", "users"))
		if err != nil || len(users) != 0 {
			t.Errorf("users dir = %v, err %v; want empty", users, err)
		}
		if sm.OpenCount() != 0 {
			t.Errorf("open count = %d after reset", sm.OpenCount())
		}
		if !sm.MappingStale() {
			t.Error("a reset alone must not mark the mapping current")
		}
		if got, _ := sm.Search("u2", "word", 10); len(got) != 0 {
			t.Errorf("old index still answers after reset: %v", got)
		}
		if err := sm.MarkMappingCurrent(); err != nil {
			t.Fatalf("MarkMappingCurrent: %v", err)
		}
		if sm.MappingStale() {
			t.Error("mapping still stale after MarkMappingCurrent")
		}
	})

	t.Run("reset waits for pinned indexes", func(t *testing.T) {
		sm := newTestSearchManager(t)
		_, release, err := sm.acquire("u1", false)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- sm.ResetUserIndexes() }()
		select {
		case err := <-done:
			t.Fatalf("reset returned while an index was pinned: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("reset: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("reset did not finish after the pin was released")
		}
	})
}

// storedDisplayFields are the only fields of the per-user index that keep a
// stored value: SearchContacts returns the contact name and email and
// SearchEvents the event title. docs/design/search.md lists the same three.
var storedDisplayFields = map[string]bool{"display_name": true, "email": true, "title": true}

// TestMailMappingKeepsNoTermVectors walks every field mapping of the per-user
// index (mail, contact and event fields share it) and pins what each keeps:
// no term vectors and no doc values anywhere, and a stored value only on the
// display fields. Every indexed document field must have an explicit mapping,
// since a dynamically mapped field would fall back to Bleve's defaults.
func TestMailMappingKeepsNoTermVectors(t *testing.T) {
	im, ok := mailIndexMapping().(*mapping.IndexMappingImpl)
	if !ok {
		t.Fatalf("mailIndexMapping returned %T, want *mapping.IndexMappingImpl", mailIndexMapping())
	}
	if len(im.TypeMapping) != 0 {
		t.Errorf("type mappings %v: every document must use the default mapping", slices.Collect(maps.Keys(im.TypeMapping)))
	}
	props := im.DefaultMapping.Properties

	tests := []struct {
		kind string
		doc  any
	}{
		{"mail", MailDocument{}},
		{"contact", ContactDocument{}},
		{"event", EventDocument{}},
	}
	mapped := map[string]bool{}
	for _, tc := range tests {
		typ := reflect.TypeOf(tc.doc)
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			t.Run(tc.kind+"/"+name, func(t *testing.T) {
				mapped[name] = true
				dm := props[name]
				if dm == nil || len(dm.Fields) == 0 {
					t.Fatalf("field %q has no explicit mapping", name)
				}
				for _, fm := range dm.Fields {
					if fm.IncludeTermVectors {
						t.Errorf("field %q keeps term vectors", name)
					}
					if fm.DocValues {
						t.Errorf("field %q keeps doc values", name)
					}
					if fm.Store != storedDisplayFields[name] {
						t.Errorf("field %q: Store = %v, want %v", name, fm.Store, storedDisplayFields[name])
					}
				}
			})
		}
	}
	for name := range props {
		if !mapped[name] {
			t.Errorf("mapping has field %q that no indexed document holds", name)
		}
	}
}

// TestIndexHoldsNoTermVectors reads the index itself: after one mail, one
// contact and one event are indexed, no term of any field, nor of the `_all`
// composite field, comes back with a term vector even when asked for one.
func TestIndexHoldsNoTermVectors(t *testing.T) {
	sm := newTestSearchManager(t)
	if err := sm.IndexMail("u1", "g1", "Lunch plans today", "a@b.test", []string{"c@d.test"},
		"pumpernickel sandwiches and pumpernickel rolls", 100, true, []string{"work"}, 1.5); err != nil {
		t.Fatal(err)
	}
	if err := sm.IndexContact("u1", "c1", "Alice Example", "alice@example.test", "555 0100", "Acme Ltd"); err != nil {
		t.Fatal(err)
	}
	if err := sm.IndexEvent("u1", "e1", "Planning meeting", "agenda text", "Room 4", 100, 200); err != nil {
		t.Fatal(err)
	}

	idx, release, err := sm.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	fields, err := idx.Fields()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fields, "_all") || !slices.Contains(fields, "body") {
		t.Fatalf("index fields %v: want _all and body", fields)
	}
	adv, err := idx.Advanced()
	if err != nil {
		t.Fatal(err)
	}
	r, err := adv.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	checked := 0
	for _, field := range fields {
		d, err := idx.FieldDict(field)
		if err != nil {
			t.Fatal(err)
		}
		for {
			e, err := d.Next()
			if err != nil {
				t.Fatal(err)
			}
			if e == nil {
				break
			}
			tfr, err := r.TermFieldReader(context.Background(), []byte(e.Term), field, true, true, true)
			if err != nil {
				t.Fatal(err)
			}
			for {
				doc, err := tfr.Next(nil)
				if err != nil {
					t.Fatal(err)
				}
				if doc == nil {
					break
				}
				checked++
				if len(doc.Vectors) > 0 {
					t.Errorf("field %q holds a term vector for a term", field)
				}
			}
			if err := tfr.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if checked < 20 {
		t.Errorf("checked %d postings; the walk did not reach the index", checked)
	}
}
