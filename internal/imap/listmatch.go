package imap

import "strings"

// maxListPatterns is how many patterns one LIST may name (RFC 5258 allows a
// list of them); each is tried against every mailbox.
const maxListPatterns = 100

// listMatcher tests mailbox names against the patterns of one LIST, with the
// meaning of imapserver.MatchList. That one retries every way to place each
// wildcard, which takes exponential time for a pattern of many wildcards and a
// name chosen to go with it. This one takes at most the product of both lengths.
type listMatcher struct {
	ref      string
	patterns []string
}

func newListMatcher(ref string, patterns []string) listMatcher {
	if ref != "" && !strings.HasSuffix(ref, "/") {
		ref += "/"
	}
	return listMatcher{ref, patterns}
}

func (m listMatcher) match(name string) bool {
	for _, p := range m.patterns {
		rest, rooted := strings.CutPrefix(p, "/")
		n, ok := name, true
		if !rooted {
			n, ok = strings.CutPrefix(name, m.ref)
		}
		if ok && wildcardMatch(n, rest) {
			return true
		}
	}
	return false
}

// wildcardMatch matches name against a pattern in which * stands for anything
// and % for anything without a "/". On a mismatch only the last wildcard of
// each kind takes one more character: an earlier one could gain nothing that
// the later one does not already allow.
func wildcardMatch(name, pattern string) bool {
	n, p := 0, 0
	star, starN := -1, 0
	pct, pctN := -1, 0
	for n < len(name) || p < len(pattern) {
		if p < len(pattern) {
			switch c := pattern[p]; {
			case c == '*':
				star, starN, pct = p, n, -1
				p++
				continue
			case c == '%':
				pct, pctN = p, n
				p++
				continue
			case n < len(name) && name[n] == c:
				n, p = n+1, p+1
				continue
			}
		}
		switch {
		case pct >= 0 && pctN < len(name) && name[pctN] != '/':
			pctN++
			n, p = pctN, pct+1
		case star >= 0 && starN < len(name):
			starN++
			n, p, pct = starN, star+1, -1
		default:
			return false
		}
	}
	return true
}

// parentNames is the set of names that have a mailbox below them.
func parentNames[T any](boxes []T, name func(T) string) map[string]bool {
	parents := map[string]bool{}
	for _, b := range boxes {
		n := name(b)
		for i := strings.LastIndexByte(n, '/'); i >= 0 && !parents[n[:i]]; i = strings.LastIndexByte(n[:i], '/') {
			parents[n[:i]] = true
		}
	}
	return parents
}
