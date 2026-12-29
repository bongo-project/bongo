package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// costStart is a recent start, so that the age of a series is what a case says.
func costStart(age time.Duration) time.Time {
	return time.Now().UTC().Add(-age).Truncate(time.Hour)
}

const costDay = 24 * time.Hour

func TestCostlySeriesAreNotStored(t *testing.T) {
	tests := []struct {
		name, rule string
		age        time.Duration
		refused    bool
	}{
		{"weekly for 50 years", "FREQ=WEEKLY", 50 * 365 * costDay, false},
		{"daily for 30 years", "FREQ=DAILY", 30 * 365 * costDay, false},
		{"yearly on 29 February", "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=29", costDay, false},
		{"a Monday 29 February", "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=29;BYDAY=MO", costDay, false},
		{"hourly, new", "FREQ=HOURLY", costDay, false},
		{"every five minutes for a week", "FREQ=MINUTELY;INTERVAL=5;COUNT=2016", costDay, false},
		{"ends before its first slot", "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR,SA,SU;UNTIL=20000101T000000Z", costDay, false},
		{"does not parse", "FREQ=SOMETIMES", costDay, false},
		{"refused without a walk", "FREQ=HOURLY;INTERVAL=2;BYHOUR=" + fmt.Sprint((costStart(0).Hour()+1)%24), 0, false},
		{"every five minutes, open", "FREQ=MINUTELY;INTERVAL=5", costDay, true},
		{"every second", "FREQ=SECONDLY", costDay, true},
		{"every second on a day that never comes", "FREQ=SECONDLY;BYMONTH=2;BYMONTHDAY=30", costDay, true},
		{"daily since the year 1000", "FREQ=DAILY", 0, true},
		{"30 February", "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30", costDay, true},
		{"30 February, once", "FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30;COUNT=1", costDay, true},
		{"30 February with an end", "FREQ=WEEKLY;BYMONTH=2;BYMONTHDAY=30;UNTIL=20400101T000000Z", costDay, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := costStart(tt.age)
			if tt.name == "daily since the year 1000" {
				start = time.Date(1000, 1, 1, 9, 0, 0, 0, time.UTC)
			}
			es, ts := newEventTestEnv(t), newCostTaskStore(t)
			_, eventErr := es.Create("u", ruleEvent(tt.rule, start))
			_, taskErr := ts.Create("u", ruleTask(tt.rule, start, ""))
			for kind, err := range map[string]error{"event": eventErr, "task": taskErr} {
				if errors.Is(err, ErrRecurrenceCost) != tt.refused || (err != nil) != tt.refused {
					t.Errorf("%s: err = %v, want refused %v", kind, err, tt.refused)
				}
			}
			events, _, err := es.ListAll("u", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			tasks, err := ts.ListAll("u")
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if tt.refused {
				want = 0
			}
			if len(events) != want || len(tasks) != want {
				t.Errorf("stored %d events and %d tasks, want %d of each", len(events), len(tasks), want)
			}
		})
	}
}

// A series that is over the limit already, because it is old or was stored by
// an earlier version, can be renamed and ended but not made another series.
func TestStoredCostlySeriesCanStillBeEdited(t *testing.T) {
	start := costStart(4 * 365 * costDay)
	tests := []struct {
		name    string
		edit    func(*bongov1.Event)
		refused bool
	}{
		{"new title", func(e *bongov1.Event) { e.Title = "Other" }, false},
		{"an end", func(e *bongov1.Event) { e.Rrule = "FREQ=HOURLY;UNTIL=" + time.Now().UTC().Format("20060102T150405Z") }, false},
		{"weekly instead", func(e *bongov1.Event) { e.Rrule = "FREQ=WEEKLY" }, false},
		{"every second instead", func(e *bongov1.Event) { e.Rrule = "FREQ=SECONDLY" }, true},
		{"an earlier start", func(e *bongov1.Event) { e.StartTime -= 3600 }, true},
		{"another zone", func(e *bongov1.Event) { e.Timezone = "Europe/Berlin" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			es := newEventTestEnv(t)
			ev := ruleEvent("FREQ=HOURLY", start)
			if err := es.Restore("u", ev.Guid, ev); err != nil {
				t.Fatal(err)
			}
			tt.edit(ev)
			if err := es.Update("u", ev.Guid, ev); errors.Is(err, ErrRecurrenceCost) != tt.refused || (err != nil) != tt.refused {
				t.Errorf("Update = %v, want refused %v", err, tt.refused)
			}
		})
	}
	t.Run("a cheap series does not become costly", func(t *testing.T) {
		es := newEventTestEnv(t)
		ev := ruleEvent("FREQ=SECONDLY;COUNT=5", costStart(costDay))
		if _, err := es.Create("u", ev); err != nil {
			t.Fatal(err)
		}
		ev.Rrule = "FREQ=SECONDLY"
		if err := es.Update("u", ev.Guid, ev); !errors.Is(err, ErrRecurrenceCost) {
			t.Errorf("Update = %v, want ErrRecurrenceCost", err)
		}
	})
	t.Run("task", func(t *testing.T) {
		ts := newCostTaskStore(t)
		old := ruleTask("FREQ=SECONDLY", costStart(costDay), "")
		if err := ts.put("u", old); err != nil {
			t.Fatal(err)
		}
		old.Summary = "Other"
		if err := ts.Update("u", old.Guid, old); err != nil {
			t.Errorf("Update of a stored task = %v", err)
		}
		if err := ts.Update("u", old.Guid, ruleTask("FREQ=SECONDLY", costStart(2*costDay), "")); !errors.Is(err, ErrRecurrenceCost) {
			t.Errorf("Update to another costly series = %v, want ErrRecurrenceCost", err)
		}
	})
}

func newCostTaskStore(t *testing.T) *TaskStore {
	t.Helper()
	es := newEventTestEnv(t)
	return NewTaskStore(es.pebble, es.applier)
}

func TestCostGateStopsCheckingAFileFullOfCostlySeries(t *testing.T) {
	var g CostGate
	weekly := ruleEvent("FREQ=WEEKLY", costStart(costDay))
	for range maxCostlySeries {
		if err := g.Check(weekly); err != nil {
			t.Fatalf("a weekly event refused: %v", err)
		}
		if err := g.Check(ruleEvent("FREQ=SECONDLY", costStart(costDay))); !errors.Is(err, ErrRecurrenceCost) {
			t.Fatalf("Check = %v, want ErrRecurrenceCost", err)
		}
	}
	if err := g.Check(weekly); !errors.Is(err, ErrRecurrenceCost) {
		t.Errorf("a recurring event after %d refusals: %v, want ErrRecurrenceCost", maxCostlySeries, err)
	}
	if err := g.Check(ruleEvent("", costStart(costDay))); err != nil {
		t.Errorf("a single event refused: %v", err)
	}
}

// A listing that runs out of its budget goes on where it stopped, gets through
// every event and returns none twice.
func TestListWithRemindersGoesOnWhereItStopped(t *testing.T) {
	es := newEventTestEnv(t)
	const n = 7
	for i := range n * 2 {
		ev := ruleEvent("FREQ=DAILY", limitStart)
		ev.Guid = fmt.Sprintf("e%02d", i)
		if i%2 == 0 {
			ev.ReminderMinutes = 10
		}
		if _, err := es.Create("u", ev); err != nil {
			t.Fatal(err)
		}
	}
	other := ruleEvent("FREQ=DAILY", limitStart)
	other.ReminderMinutes = 10
	if _, err := es.Create("u2", other); err != nil {
		t.Fatal(err)
	}
	from, to := limitStart.Unix(), limitStart.Add(time.Hour).Unix()

	all, next, err := es.ListWithReminders("u", from, to, "", time.Hour)
	if err != nil || next != "" || len(all) != n {
		t.Fatalf("whole listing = %d events, next %q, %v; want %d and no next", len(all), next, err, n)
	}

	seen, key, passes := map[string]int{}, "", 0
	for {
		passes++
		if passes > 2*n {
			t.Fatal("the listing does not come to an end")
		}
		var evs []*bongov1.Event
		if evs, key, err = es.ListWithReminders("u", from, to, key, time.Nanosecond); err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			seen[e.Guid]++
		}
		if key == "" {
			break
		}
	}
	if passes < 2 {
		t.Error("the budget never stopped the listing")
	}
	if len(seen) != n {
		t.Errorf("listed %d events, want %d", len(seen), n)
	}
	for guid, times := range seen {
		if times != 1 {
			t.Errorf("%s listed %d times", guid, times)
		}
	}
}
