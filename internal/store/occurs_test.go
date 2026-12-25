package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

func TestOccursIn(t *testing.T) {
	day := func(y, m, d int) time.Time { return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC) }
	at := day(2030, 5, 6).Add(9 * time.Hour).Unix()
	ev := func(rule, raw string) *bongov1.Event {
		return &bongov1.Event{StartTime: at, EndTime: at + 3600, Rrule: rule, IcalRaw: []byte(raw)}
	}
	moved := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\n" +
		"BEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20300101T000000Z\r\nDTSTART:20300506T090000Z\r\nDTEND:20300506T100000Z\r\nRRULE:FREQ=WEEKLY;COUNT=2\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20300101T000000Z\r\nRECURRENCE-ID:20300513T090000Z\r\nDTSTART:20300615T090000Z\r\nDTEND:20300615T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	tests := []struct {
		name       string
		e          *bongov1.Event
		start, end time.Time
		want       bool
	}{
		{"single inside", ev("", ""), day(2030, 5, 6), day(2030, 5, 7), true},
		{"single after the range", ev("", ""), day(2030, 5, 5), day(2030, 5, 6), false},
		{"single ends at the start", ev("", ""), time.Unix(at+3600, 0), time.Time{}, false},
		{"no end", ev("", ""), day(2030, 1, 1), time.Time{}, true},
		{"no start", ev("", ""), time.Time{}, day(2030, 1, 1), false},
		{"zero length at the start", &bongov1.Event{StartTime: at, EndTime: at}, time.Unix(at, 0), time.Time{}, true},
		{"all day without an end", &bongov1.Event{StartTime: day(2030, 5, 6).Unix(), EndTime: day(2030, 5, 6).Unix(), AllDay: true}, day(2030, 5, 6).Add(time.Hour), day(2030, 5, 7), true},
		{"weekly later", ev("FREQ=WEEKLY", ""), day(2031, 1, 1), day(2031, 1, 9), true},
		{"weekly between", ev("FREQ=WEEKLY", ""), day(2030, 5, 7), day(2030, 5, 12), false},
		{"ended", ev("FREQ=WEEKLY;COUNT=2", ""), day(2030, 6, 1), day(2030, 7, 1), false},
		{"moved instance", ev("FREQ=WEEKLY;COUNT=2", moved), day(2030, 6, 15), day(2030, 6, 16), true},
		{"slot it left", ev("FREQ=WEEKLY;COUNT=2", moved), day(2030, 5, 13), day(2030, 5, 14), false},
		{"unreadable rule", ev("FREQ=NEVER", ""), day(2040, 1, 1), day(2040, 1, 2), true},
		{"walk gives up", ev("FREQ=SECONDLY", ""), day(2090, 1, 1), day(9999, 1, 1), true},
		{"extra dates", ev("", "RDATE:20400101T000000Z"), day(2040, 1, 1), day(2040, 1, 2), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			began := time.Now()
			if got := OccursIn(tc.e, tc.start, tc.end); got != tc.want {
				t.Errorf("OccursIn = %v, want %v", got, tc.want)
			}
			if d := time.Since(began); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
}

// One listing copies a bounded number of instances over all the series of a
// user; a series that no longer fits is reported and shown once.
func TestListByDateRangeSharesOneLimit(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	s := NewEventStore(ps, &directApplier{store: ps})
	start := time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC)
	const series = 6
	for i := range series {
		if _, err := s.Create("u1", &bongov1.Event{Guid: fmt.Sprint("e", i), StartTime: start.Unix(), EndTime: start.Unix() + 60, Rrule: "FREQ=HOURLY"}); err != nil {
			t.Fatal(err)
		}
	}
	// Five years of an hourly series are 43,800 instances, under the limit of
	// one series; six series are over the limit of the listing.
	events, refused, err := s.ListByDateRangeChecked("u1", start.Unix(), start.AddDate(5, 0, 0).Unix(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) == 0 || len(refused) == series {
		t.Errorf("%d of %d series refused", len(refused), series)
	}
	if n := listCloneCap/instanceCost + series; len(events) > n {
		t.Errorf("%d instances, at most %d", len(events), n)
	}
}

func TestEachStops(t *testing.T) {
	ps, err := NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	s := NewEventStore(ps, &directApplier{store: ps})
	for i := range 3 {
		if _, err := s.Create("u1", &bongov1.Event{Guid: fmt.Sprint("e", i)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	err = s.Each(ctx, "u1", func(*bongov1.Event) error { n++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || n != 1 {
		t.Errorf("after cancel: %d events, %v", n, err)
	}
}
