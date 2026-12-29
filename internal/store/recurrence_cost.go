package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teambition/rrule-go"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// The limits at the top of recurrence.go bound what one read of one series
// costs. A user can store any number of series, and the reminder workers read
// all of them each minute, so a series that costs close to those limits is not
// stored in the first place: Create and Update of events and tasks refuse it
// with ErrRecurrenceCost. A rule the expander refuses without walking it is
// cheap to read and is stored as before.

// ErrRecurrenceCost is returned by a write whose recurrence rule costs too much
// to expand: it recurs too often for too long, or the rule library searches
// thousands of years for an occurrence that never comes.
var ErrRecurrenceCost = errors.New("the event repeats too often to be stored")

const (
	// storedWalkCap bounds the slots between the start of a series and one
	// year from now (or from its start, if that is later), in the units of
	// seriesWalkCap. A daily series passes for 54 years and an hourly one for
	// two; one that recurs every five minutes needs an end within ten weeks.
	storedWalkCap = 20000
	// storedWalkAhead is how far past now the walk of the check goes.
	storedWalkAhead = 366 * 24 * time.Hour
)

// CheckEventCost returns ErrRecurrenceCost for an event Create would refuse.
// A caller with more than one write to make asks before the first.
func CheckEventCost(event *bongov1.Event) error {
	if costly(eventSet(event), time.Now()) {
		return ErrRecurrenceCost
	}
	return nil
}

// eventSet returns the recurrence set of an event, nil when it does not recur
// or the expander refuses the rule without walking it.
func eventSet(event *bongov1.Event) *recurrenceSet {
	if event == nil || event.Rrule == "" {
		return nil
	}
	// The exceptions do not change what the walk costs.
	s, err := newRecurrenceSet(&bongov1.Event{
		StartTime: event.StartTime, EndTime: event.EndTime, AllDay: event.AllDay,
		Timezone: event.Timezone, Rrule: event.Rrule,
	})
	if err != nil {
		return nil
	}
	return s
}

func taskSet(task *bongov1.Task) *recurrenceSet {
	if t := newTodoSet(task); t != nil {
		return t.recurrenceSet
	}
	return nil
}

// costly reports whether the walk of the series passes storedWalkCap, or its
// rule never recurs and only the library can tell.
func costly(s *recurrenceSet, now time.Time) bool {
	if s == nil {
		return false
	}
	until := now
	if start := time.Unix(s.event.StartTime, 0); start.After(until) {
		until = start
	}
	until = until.Add(storedWalkAhead)
	c := &cursor{s: s, limit: storedWalkCap}
	for {
		_, ok, err := c.step(until)
		if err != nil {
			return true
		}
		if !ok {
			break
		}
	}
	return c.spent == 0 && !everRecurs(s)
}

// everRecurs reports whether the rule yields a slot when its UNTIL and COUNT
// are left out. A series whose UNTIL lies before its first slot is empty but
// cheap: the library stops at that slot.
func everRecurs(s *recurrenceSet) bool {
	opt := s.rule.OrigOptions
	opt.Until, opt.Count = time.Time{}, 0
	rule, err := rrule.NewRRule(opt)
	if err != nil {
		return true // nothing walks a rule that cannot be built
	}
	c := &cursor{s: &recurrenceSet{rule: rule, stepCost: 1}}
	_, ok, _ := c.step(time.Time{})
	return ok
}

// checkCost refuses a write that stores the series next in place of old (nil
// for none). A series that was let in and has grown past the limit with the
// years, or was stored before there was one, can still be edited: only its end
// may change, which never makes a walk pass seriesWalkCap.
func checkCost(next *recurrenceSet, old func() *recurrenceSet) error {
	now := time.Now()
	if !costly(next, now) {
		return nil
	}
	if old != nil {
		if prev := old(); prev != nil && sameSteps(prev, next) && costly(prev, now) {
			return nil
		}
	}
	return ErrRecurrenceCost
}

// sameSteps reports whether two series step through the same slots and differ
// at most in where they end.
func sameSteps(a, b *recurrenceSet) bool {
	return a.event.StartTime == b.event.StartTime && a.event.AllDay == b.event.AllDay &&
		a.event.Timezone == b.event.Timezone &&
		slices.Equal(ruleSteps(a.event.Rrule), ruleSteps(b.event.Rrule))
}

// ruleSteps returns the parts of a rule other than UNTIL and COUNT, sorted.
func ruleSteps(rule string) []string {
	var parts []string
	for _, p := range strings.Split(strings.ToUpper(rule), ";") {
		if p = strings.TrimSpace(p); p != "" && !strings.HasPrefix(p, "UNTIL=") && !strings.HasPrefix(p, "COUNT=") {
			parts = append(parts, p)
		}
	}
	slices.Sort(parts)
	return parts
}

// maxCostlySeries is how many series of one file a CostGate checks and refuses
// before it refuses the rest unchecked: a check that fails can take some tens
// of milliseconds.
const maxCostlySeries = 100

// CostGate checks the events of one file (an import, a subscribed feed). The
// zero value is ready to use.
type CostGate struct{ refused int }

// Check is CheckEventCost, and refuses every recurring event once
// maxCostlySeries were refused.
func (g *CostGate) Check(event *bongov1.Event) error {
	if event.GetRrule() == "" {
		return nil
	}
	if g.refused >= maxCostlySeries {
		return fmt.Errorf("%w (too many such events in one file)", ErrRecurrenceCost)
	}
	err := CheckEventCost(event)
	if err != nil {
		g.refused++
	}
	return err
}
