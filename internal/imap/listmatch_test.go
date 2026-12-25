package imap

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"
)

// The matcher answers as the library's does.
func TestListMatcherAgreesWithLibrary(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	text := func(alphabet string, n int) string {
		b := make([]byte, r.IntN(n+1))
		for i := range b {
			b[i] = alphabet[r.IntN(len(alphabet))]
		}
		return string(b)
	}
	matched := 0
	for range 300_000 {
		name, ref, pattern := text("ab/", 8), text("ab/", 2), text("ab/*%", 6)
		want := imapserver.MatchList(name, '/', ref, pattern)
		if got := newListMatcher(ref, []string{pattern}).match(name); got != want {
			t.Fatalf("name %q ref %q pattern %q = %v, want %v", name, ref, pattern, got, want)
		}
		if want {
			matched++
		}
	}
	if matched < 10_000 {
		t.Errorf("only %d of the cases match", matched)
	}
}

func TestListMatcherManyWildcards(t *testing.T) {
	name := strings.Repeat("a", 255)
	start := time.Now()
	for _, w := range []string{"*", "%", "*%"} {
		if newListMatcher("", []string{strings.Repeat(w+"a", 60) + "b"}).match(name) {
			t.Error("matched")
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
}

func TestParentNames(t *testing.T) {
	got := parentNames([]string{"a/b/c", "a/b", "d", "e/f"}, func(s string) string { return s })
	if len(got) != 3 || !got["a"] || !got["a/b"] || !got["e"] {
		t.Errorf("parents = %v", got)
	}
}
