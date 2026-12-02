package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/mapping"

	"github.com/bongo-project/bongo/internal/store"
)

// realMapping builds a small index through the server's own search manager and
// reads its mapping back, as the tool does after a load.
func realMapping(t *testing.T) (mappingJSON []byte, userID string) {
	t.Helper()
	dir := t.TempDir()
	sm, err := store.NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	userID = "11111111-2222-4333-8444-555555555555"
	if err := sm.IndexMail(userID, "g1", "hello", "a@bongo.test", []string{"b@bongo.test"}, "body text", 1, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := sm.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := readMapping(filepath.Join(dir, "search", "users", userID))
	if err != nil {
		t.Fatal(err)
	}
	return legacyMapping(t, b), userID
}

// legacyMapping turns the server's mapping back into the one it had before the
// search index stopped storing text: every text field stored and with term
// vectors. The tool's variants switch those flags off, and they are already
// off in the server's mapping now, so the variant tests start from the old
// shape to prove the switches still flip what they say.
func legacyMapping(t *testing.T, current []byte) []byte {
	t.Helper()
	m := mapping.NewIndexMapping()
	if err := json.Unmarshal(current, m); err != nil {
		t.Fatal(err)
	}
	for _, sub := range m.DefaultMapping.Properties {
		for _, f := range sub.Fields {
			if f.Type == "text" {
				f.Store = true
				f.IncludeTermVectors = true
			}
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fieldFlags flattens the default mapping to "property.index" -> flags.
func fieldFlags(t *testing.T, mappingJSON []byte) map[string]map[string]any {
	t.Helper()
	var doc struct {
		Default struct {
			Properties map[string]struct {
				Fields []map[string]any `json:"fields"`
			} `json:"properties"`
		} `json:"default_mapping"`
	}
	if err := json.Unmarshal(mappingJSON, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for name, p := range doc.Default.Properties {
		for i, f := range p.Fields {
			out[fmt.Sprintf("%s.%d", name, i)] = f
		}
	}
	return out
}

func TestVariantMappingFlipsOnlyTheIntendedFlags(t *testing.T) {
	base, _ := realMapping(t)
	baseFlags := fieldFlags(t, base)
	if len(baseFlags) == 0 || baseFlags["body.0"] == nil {
		t.Fatalf("the base mapping has no body field: %v", baseFlags)
	}
	if baseFlags["body.0"]["store"] != true || baseFlags["body.0"]["include_term_vectors"] != true {
		t.Fatalf("the server's body field is expected to store and keep term vectors; got %v", baseFlags["body.0"])
	}
	for _, v := range bleveVariants {
		t.Run(v.Name, func(t *testing.T) {
			m, err := variantMapping(base, v)
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			got := fieldFlags(t, b)
			if len(got) != len(baseFlags) {
				t.Fatalf("fields = %d, want %d", len(got), len(baseFlags))
			}
			for key, want := range baseFlags {
				expect := map[string]any{}
				for k, val := range want {
					expect[k] = val
				}
				name, _, _ := strings.Cut(key, ".")
				if v.BodyStoreOff && name == "body" || v.SubjectStoreOff && name == "subject" {
					delete(expect, "store") // bleve omits a false flag
				}
				if v.TermVectorsOff && want["type"] == "text" {
					delete(expect, "include_term_vectors")
				}
				if !reflect.DeepEqual(got[key], expect) {
					t.Errorf("%s = %v, want %v", key, got[key], expect)
				}
			}
		})
	}
}

func TestBodyStoreOffKeepsSearchButNotTheStoredBody(t *testing.T) {
	base, user := realMapping(t)
	docs := map[string][]mailDoc{user: {
		{"g1", store.MailDocument{Subject: "quarterly report", From: "a@bongo.test", Body: "the zebra crossed the river", Date: 1}},
		{"g2", store.MailDocument{Subject: "lunch", From: "b@bongo.test", Body: "nothing to see", Date: 2}},
	}}
	dir := t.TempDir()
	for _, v := range []bleveVariant{bleveVariants[0], bleveVariants[1]} {
		m, err := variantMapping(base, v)
		if err != nil {
			t.Fatal(err)
		}
		res, err := buildVariant(dir, m, v, modeBatched, []string{user}, docs)
		if err != nil {
			t.Fatal(err)
		}
		if res.Docs != 2 || res.Index.Files == 0 || res.Index.Allocated == 0 || res.Settled.Allocated == 0 {
			t.Fatalf("%s result = %+v", v.Name, res)
		}
		idx, err := bleve.Open(filepath.Join(dir, modeBatched+"-"+v.Name, "0"))
		if err != nil {
			t.Fatal(err)
		}
		req := bleve.NewSearchRequest(bleve.NewMatchQuery("zebra"))
		req.Fields = []string{"body", "subject"}
		sr, err := idx.Search(req)
		if err != nil {
			t.Fatal(err)
		}
		if sr.Total != 1 || sr.Hits[0].ID != "g1" {
			t.Fatalf("%s: search for zebra = %+v, want g1", v.Name, sr.Hits)
		}
		_, hasBody := sr.Hits[0].Fields["body"]
		if want := !v.BodyStoreOff; hasBody != want {
			t.Errorf("%s: stored body present = %v, want %v", v.Name, hasBody, want)
		}
		if _, ok := sr.Hits[0].Fields["subject"]; !ok {
			t.Errorf("%s: subject should stay stored", v.Name)
		}
		if err := idx.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMeasureFixedCost(t *testing.T) {
	base, _ := realMapping(t)
	rep := &bleveReport{}
	if err := measureFixedCost(t.TempDir(), base, rep); err != nil {
		t.Fatal(err)
	}
	if rep.EmptyIndex == nil || rep.OneSmallDocIndex == nil {
		t.Fatalf("report = %+v", rep)
	}
	if rep.EmptyIndex.Docs != 0 || rep.OneSmallDocIndex.Docs != 1 {
		t.Errorf("documents = %d and %d, want 0 and 1", rep.EmptyIndex.Docs, rep.OneSmallDocIndex.Docs)
	}
	if rep.EmptyIndex.Settled.Allocated <= 0 || rep.OneSmallDocIndex.Settled.Allocated < rep.EmptyIndex.Settled.Allocated {
		t.Errorf("sizes = %d empty, %d with one document", rep.EmptyIndex.Settled.Allocated, rep.OneSmallDocIndex.Settled.Allocated)
	}
}

func TestDocCaptureKeepsOnlyTheFirstUsers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "docs.jsonl")
	c, err := newDocCapture(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	// The accounts are created out of plan order, as parallel workers do; the
	// third is outside the first two of the plan and is left out.
	c.user(1, "u2")
	c.user(0, "u1")
	c.user(2, "u3")
	for _, u := range []string{"u2", "u3", "u1", "u2", "u3", "u1"} {
		c.hook(indexedMail{UserID: u, GUID: u + "-g", Subject: "s", From: "f", Body: "b", ReceivedAt: 9, SpamScore: []float64{1.5}})
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	got, err := readCapturedDocs(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.count != 4 || len(got.users) != 2 || got.users[0] != "u1" || got.users[1] != "u2" {
		t.Fatalf("captured = %+v", got)
	}
	if got.byUser["u1"][0].doc.SpamScore != 1.5 || got.byUser["u1"][0].doc.Date != 9 {
		t.Errorf("document lost fields: %+v", got.byUser["u1"][0])
	}
	if _, err := newDocCapture(path, 2); err == nil {
		t.Error("an existing sidecar must not be overwritten")
	}
}
