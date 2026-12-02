package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
)

// Body text modes. random is the original generator and stays the default, so
// plans, state files and baselines made before the option existed are
// unchanged. words draws pseudo-words with a Zipf frequency, which gives a term
// dictionary and a compression ratio nearer to real mail.
const (
	bodyTextRandom = "random"
	bodyTextWords  = "words"
)

func parseBodyText(s string) (string, error) {
	switch s {
	case "", bodyTextRandom:
		return bodyTextRandom, nil
	case bodyTextWords:
		return bodyTextWords, nil
	}
	return "", fmt.Errorf("--body-text must be %s or %s, not %q", bodyTextRandom, bodyTextWords, s)
}

// textBody renders n or slightly more bytes of body text in the plan's mode.
func (s PlanSpec) textBody(seed uint64, n int) string {
	if s.BodyText == bodyTextWords {
		return wordsBody(seed, n)
	}
	return textBody(seed, n)
}

const (
	// wordVocabulary is the number of distinct words the Zipf draw can pick.
	wordVocabulary = 30000
	// wordZipfExponent is near 1, as for natural language.
	wordZipfExponent = 1.07
	// wordsPerSentence is the mean sentence length in words.
	wordsPerSentence = 14
)

var syllables = [...]string{
	"ba", "be", "bi", "bo", "ca", "ce", "co", "cu", "da", "de", "di", "do", "fa", "fe", "fi", "fo",
	"ga", "ge", "go", "gu", "ha", "he", "hi", "ho", "la", "le", "li", "lo", "ma", "me", "mi", "mo",
	"na", "ne", "ni", "no", "pa", "pe", "pi", "po", "ra", "re", "ri", "ro", "sa", "se", "si", "so",
	"ta", "te", "ti", "to", "va", "ve", "vi", "vo", "wa", "we", "wi", "wo", "za", "ze", "zi", "zu",
}

// zipfWords holds the vocabulary and the cumulative Zipf weights. It is built
// once and read only, so load workers share it.
type zipfWords struct {
	words []string
	cum   []float64
}

var wordTable = sync.OnceValue(func() *zipfWords {
	t := &zipfWords{words: make([]string, wordVocabulary), cum: make([]float64, wordVocabulary)}
	total := 0.0
	for i := range t.words {
		t.words[i] = pseudoWord(i)
		total += 1 / math.Pow(float64(i+1), wordZipfExponent)
		t.cum[i] = total
	}
	for i := range t.cum {
		t.cum[i] /= total
	}
	return t
})

// pseudoWord spells rank i as base-64 syllables, so the frequent low ranks are
// short words and the rare ones long, as in a natural language.
func pseudoWord(i int) string {
	var b strings.Builder
	n := i
	for {
		b.WriteString(syllables[n%len(syllables)])
		n /= len(syllables)
		if n == 0 {
			break
		}
	}
	return b.String()
}

// wordsBody renders prose of pseudo-words: sentences, capitals, lines wrapped
// at 72 columns with CRLF. The same seed gives the same text.
func wordsBody(seed uint64, n int) string {
	t := wordTable()
	// #nosec G404 -- deterministic test data, not a security boundary.
	rng := rand.New(rand.NewPCG(seed, 1))
	var b strings.Builder
	b.Grow(n + 16)
	col := 0
	start := true
	for b.Len() < n {
		w := t.words[min(sort.SearchFloat64s(t.cum, rng.Float64()), len(t.words)-1)]
		end := rng.IntN(wordsPerSentence) == 0
		if start {
			w = strings.ToUpper(w[:1]) + w[1:]
		}
		if end {
			w += "."
		}
		if col > 0 && col+1+len(w) > 72 {
			b.WriteString("\r\n")
			col = 0
		}
		if col > 0 {
			b.WriteByte(' ')
			col++
		}
		b.WriteString(w)
		col += len(w)
		start = end
	}
	return b.String()
}
