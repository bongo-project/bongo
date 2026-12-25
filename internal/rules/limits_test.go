package rules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestValidPattern(t *testing.T) {
	for pattern, want := range map[string]bool{
		"invoice|rechnung":         true,
		`^\[(ANN|NEWS)\] .{1,80}$`: true,
		"a{0,1000}":                true,
		"":                         true,
		"(":                        false,
		"a{1001}":                  false,
		"(.{0,30}a){0,30}" + "b{0,900}{0,1}(.{0,1000}x){0,1}.{0,1000}.{0,1000}.{0,1000}.{0,1000}": false,
		strings.Repeat(".{0,1000}", 6): false,
	} {
		if got := ValidPattern(pattern); got != want {
			t.Errorf("ValidPattern(%.40q) = %v", pattern, got)
		}
	}
}

func bodyRule(id, pattern string) *bongov1.FilterRule {
	return &bongov1.FilterRule{Id: id, Enabled: true, Conditions: []*bongov1.Condition{{Field: "body", Operator: "matches", Value: pattern}}}
}

// Many costly rules stop at a fixed amount of work: the rules judged before that
// apply, the others do not, and the answer is the same each time.
func TestOneMessageHasABudget(t *testing.T) {
	msg := &Message{Meta: &bongov1.MailMeta{Subject: "hi"}, BodyText: strings.Repeat("a", maxRuleBodyText)}
	list := []*bongov1.FilterRule{bodyRule("first", "^a")}
	for i := range MaxRulesPerUser {
		r := bodyRule(fmt.Sprint(i), "")
		for j := range 20 {
			r.Conditions = append(r.Conditions, &bongov1.Condition{Field: "body", Operator: "matches", Value: fmt.Sprintf(`(\w{1,400}\s?){2}[^z%d]`, i*20+j)})
		}
		list = append(list, r)
	}
	list = append(list, bodyRule("last", "^a"))

	e := NewEngine()
	start := time.Now()
	got := e.MatchingRules(list, msg)
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %v", d)
	}
	if len(got) == 0 || got[0].Id != "first" || got[len(got)-1].Id == "last" {
		t.Fatalf("%d rules matched", len(got))
	}
	if again := e.MatchingRules(list, msg); len(again) < len(got) {
		t.Errorf("%d rules the second time, %d before", len(again), len(got))
	}
	if n := e.patterns.size; n > maxCachedSize {
		t.Errorf("cache holds %d", n)
	}

	// "any" and "not_contains" do not turn true when the work is used up.
	ev := e.evaluate(msg)
	ev.budget = 10
	r := &bongov1.FilterRule{Match: MatchAny, Conditions: []*bongov1.Condition{
		{Field: "body", Operator: "matches", Value: "a"}, {Field: "body", Operator: "not_contains", Value: "z"}, {Field: "subject", Operator: "equals", Value: "hi"},
	}}
	if ev.matchConditions(r) {
		t.Error("a rule matched without work left")
	}
}

func TestPatternCacheIsBounded(t *testing.T) {
	var c patternCache
	for i := range 3 * maxCachedSize / 1000 {
		c.get(fmt.Sprintf("a{0,1000}%d", i))
		if c.size > maxCachedSize {
			t.Fatalf("the cache holds %d instructions", c.size)
		}
	}
	if _, compiled := c.get("x"); !compiled {
		t.Error("a new pattern was found in the cache")
	}
	if _, compiled := c.get("x"); compiled {
		t.Error("the same pattern was compiled twice")
	}
}

func TestOrdinaryRulesFitTheBudget(t *testing.T) {
	msg := &Message{Meta: &bongov1.MailMeta{Subject: "hi"}, BodyText: strings.Repeat("a ", maxRuleBodyText/2)}
	var list []*bongov1.FilterRule
	for i := range MaxRulesPerUser {
		r := bodyRule(fmt.Sprint(i), fmt.Sprintf("invoice|rechnung|factura %d", i))
		r.Match = MatchAny
		r.Conditions = append(r.Conditions,
			&bongov1.Condition{Field: "body", Operator: "contains", Value: "nothing"},
			&bongov1.Condition{Field: "subject", Operator: "matches", Value: "^h"})
		list = append(list, r)
	}
	if got := len(NewEngine().MatchingRules(list, msg)); got != MaxRulesPerUser {
		t.Errorf("%d of %d rules applied", got, MaxRulesPerUser)
	}
}

func TestLongHeaderIsCutForPatterns(t *testing.T) {
	msg := &Message{Meta: &bongov1.MailMeta{}, Headers: map[string]string{"x-a": strings.Repeat("a", maxMatchText) + "END"}}
	cond := func(op, v string) *bongov1.Condition {
		return &bongov1.Condition{Field: "header:X-A", Operator: op, Value: v}
	}
	ev := NewEngine().evaluate(msg)
	if ev.matchCondition(cond("matches", "END")) || !ev.matchCondition(cond("matches", "^aaa")) || !ev.matchCondition(cond("contains", "end")) {
		t.Error("the pattern must see the start of the value, and contains all of it")
	}
}

type countingApplier struct {
	RaftApplier
	n      int
	cancel func()
}

func (a *countingApplier) ApplyCommand(cmd *bongov1.RaftCommand, d time.Duration) error {
	a.n++
	if a.cancel != nil {
		a.cancel()
	}
	return a.RaftApplier.ApplyCommand(cmd, d)
}

func TestReorderWritesOnlyWhatChanges(t *testing.T) {
	rs, _ := newMigrationStore(t)
	for i, id := range []string{"a", "b", "c"} {
		if err := rs.Save("u1", &bongov1.FilterRule{Id: id, Priority: int32(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	app := &countingApplier{RaftApplier: rs.applier}
	rs.applier = app
	ctx := context.Background()
	for _, bad := range [][]string{{"a", "a"}, {"b", "x"}, {"c", "b", "a", "a"}} {
		if err := rs.Reorder(ctx, "u1", bad); !errors.Is(err, ErrRuleOrder) || app.n != 0 {
			t.Errorf("%v: err %v, %d writes", bad, err, app.n)
		}
	}
	if err := rs.Reorder(ctx, "u1", []string{"a", "c", "b"}); err != nil || app.n != 2 {
		t.Errorf("err %v, %d writes, want 2", err, app.n)
	}
	ctx, app.cancel = context.WithCancel(ctx)
	if err := rs.Reorder(ctx, "u1", []string{"b", "c", "a"}); !errors.Is(err, context.Canceled) || app.n != 3 {
		t.Errorf("err %v, %d writes after the client went away", err, app.n)
	}
}
