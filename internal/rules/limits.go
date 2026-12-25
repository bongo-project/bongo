package rules

import (
	"log/slog"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
)

const (
	// MaxRulesPerUser is how many filter rules one user can have.
	MaxRulesPerUser = 100

	// maxPatternSize bounds the compiled size of a "matches" pattern, in
	// instructions. A repeat counts as often as it repeats: a{0,1000} is 1000.
	maxPatternSize = 5000

	// maxMatchText bounds the text one pattern is run against, in bytes. The
	// body is cut to the same length when a message is parsed.
	maxMatchText = maxRuleBodyText

	// messageBudget bounds the work all rules of a user do for one message, in
	// steps: pattern size times text length for a pattern. It is about a second
	// at worst and far above what ordinary rules need (a short pattern against
	// the whole body is some 100,000). It counts steps and not time, so a rule
	// set gives the same answer on a busy server.
	messageBudget = 50_000_000

	// compileCost is charged per instruction of a pattern that is not cached.
	compileCost = 200

	// maxCachedSize bounds the pattern cache, in instructions of all patterns.
	maxCachedSize = 500_000
)

// ValidPattern reports whether a "matches" condition can use pattern: it is a
// valid regular expression and not too large to run for every message.
func ValidPattern(pattern string) bool {
	_, ok := patternSize(pattern)
	return ok
}

// patternSize estimates the compiled size of pattern without compiling it.
func patternSize(pattern string) (int, bool) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 0, false
	}
	n := treeSize(re)
	return n, n <= maxPatternSize
}

// treeSize is at most a little more than maxPatternSize, so nested repeats
// cannot overflow it.
func treeSize(re *syntax.Regexp) int {
	n := 1
	switch re.Op {
	case syntax.OpLiteral:
		n = len(re.Rune)
	case syntax.OpCharClass:
		n += len(re.Rune) / 32
	}
	for _, sub := range re.Sub {
		if n += treeSize(sub); n > maxPatternSize {
			return maxPatternSize + 1
		}
	}
	if re.Op == syntax.OpRepeat {
		n *= max(re.Min, re.Max, 1)
	}
	return min(n, maxPatternSize+1)
}

// patternCache keeps compiled patterns, so that a message does not compile a
// user's patterns again. The zero value is ready.
type patternCache struct {
	mu    sync.Mutex
	size  int
	items map[string]cachedPattern
}

type cachedPattern struct {
	re   *regexp.Regexp // nil when the pattern cannot be used
	size int
}

// get returns the compiled pattern and whether it had to be compiled.
func (c *patternCache) get(pattern string) (p cachedPattern, compiled bool) {
	c.mu.Lock()
	p, ok := c.items[pattern]
	c.mu.Unlock()
	if ok {
		return p, false
	}
	size, ok := patternSize(pattern)
	if ok {
		p.re, _ = regexp.Compile(pattern)
	}
	p.size = size + 1

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil || c.size+p.size > maxCachedSize {
		c.items, c.size = make(map[string]cachedPattern), 0
	}
	if _, ok := c.items[pattern]; !ok {
		c.items[pattern] = p
		c.size += p.size
	}
	return p, true
}

// evaluation is the state of judging one message by one user's rules.
type evaluation struct {
	msg      *Message
	patterns *patternCache
	budget   int
}

func (e *Engine) evaluate(msg *Message) *evaluation {
	return &evaluation{msg: msg, patterns: &e.patterns, budget: messageBudget}
}

// spend takes steps from the budget and reports whether they were left. Once
// it is used up every condition is false and no further rule is judged.
func (ev *evaluation) spend(steps int) bool {
	if ev.budget < 0 {
		return false
	}
	ev.budget -= steps
	return ev.budget >= 0
}

func (ev *evaluation) spent(ruleID string) bool {
	if ev.budget >= 0 {
		return false
	}
	slog.Warn("rules: the rules of this user need too much work for one message; this rule and those after it were not applied", "rule_id", ruleID)
	return true
}

// match runs pattern against value. It is false for a pattern that cannot be
// used, for example one stored before patterns were checked.
func (ev *evaluation) match(pattern, value string) bool {
	p, compiled := ev.patterns.get(pattern)
	if compiled && !ev.spend(p.size*compileCost) || p.re == nil {
		return false
	}
	if len(value) > maxMatchText {
		value = strings.ToValidUTF8(value[:maxMatchText], "")
	}
	return ev.spend(p.size*(len(value)+1)) && p.re.MatchString(value)
}
