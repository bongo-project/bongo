package main

import (
	"strings"
	"testing"
)

func TestParseBodyText(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", bodyTextRandom, false},
		{"random", bodyTextRandom, false},
		{"words", bodyTextWords, false},
		{"Words", "", true},
		{"lorem", "", true},
	}
	for _, tt := range tests {
		got, err := parseBodyText(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("parseBodyText(%q) = %q, %v", tt.in, got, err)
		}
	}
}

func TestWordsBodyDeterministicAndSized(t *testing.T) {
	a, b := wordsBody(7, 4000), wordsBody(7, 4000)
	if a != b {
		t.Fatal("same seed gave different text")
	}
	if wordsBody(8, 4000) == a {
		t.Fatal("different seeds gave the same text")
	}
	if len(a) < 4000 || len(a) > 4100 {
		t.Fatalf("length %d, want 4000 to 4100", len(a))
	}
	for _, line := range strings.Split(a, "\r\n") {
		if len(line) > 72 {
			t.Fatalf("line of %d bytes, want at most 72", len(line))
		}
	}
	if strings.Contains(strings.ReplaceAll(a, "\r\n", ""), "\n") {
		t.Fatal("bare LF in text")
	}
}

// TestWordsBodyZipfSpread checks the draw is heavy-tailed: the commonest word
// takes a visible share and the dictionary is far smaller than the word count,
// where the random mode makes nearly every word unique.
func TestWordsBodyZipfSpread(t *testing.T) {
	distinct := func(text string) (top, total, uniq int) {
		counts := map[string]int{}
		for _, w := range strings.Fields(strings.ToLower(strings.ReplaceAll(text, ".", ""))) {
			counts[w]++
			total++
		}
		for _, c := range counts {
			top = max(top, c)
		}
		return top, total, len(counts)
	}
	top, total, uniq := distinct(wordsBody(1, 400_000))
	if share := float64(top) / float64(total); share < 0.03 || share > 0.15 {
		t.Errorf("top word share = %.3f, want between 0.03 and 0.15", share)
	}
	if ratio := float64(uniq) / float64(total); ratio > 0.25 {
		t.Errorf("distinct words are %.2f of all words, want a heavy tail below 0.25", ratio)
	}
	_, rtotal, runiq := distinct(textBody(1, 400_000))
	if float64(runiq)/float64(rtotal) < 0.5 {
		t.Errorf("the random mode should be mostly unique words; got %d of %d", runiq, rtotal)
	}
}

// TestDefaultBodyTextUnchanged pins the default bytes and the state header, so
// an existing plan, baseline or resumed seed is not disturbed.
func TestDefaultBodyTextUnchanged(t *testing.T) {
	spec := PlanSpec{Seed: 1, Users: 1, MPU: 1, Domain: "bongo.test", Sizes: []weighted[int]{{2048, 1}},
		Folders: []weighted[string]{{"INBOX", 1}}, PoolSize: 1, DedupMin: 32 << 10}
	if got, want := spec.textBody(42, 500), textBody(42, 500); got != want {
		t.Fatal("the default mode must be the original generator")
	}
	base := spec.header()
	if base.BodyText != "" {
		t.Errorf("default header BodyText = %q, want empty", base.BodyText)
	}
	spec.BodyText = bodyTextRandom
	if h := spec.header(); h != base {
		t.Errorf("random header = %+v, want the default header %+v", h, base)
	}
	spec.BodyText = bodyTextWords
	words := spec.header()
	if words.BodyText != bodyTextWords || words.diff(base) != "body-text" {
		t.Errorf("words header %+v must differ from random by body-text only", words)
	}
	if spec.textBody(42, 500) == textBody(42, 500) {
		t.Error("words mode produced the random text")
	}
}
