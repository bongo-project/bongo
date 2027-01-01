package templates

import "testing"

func TestWeekNavigationAcrossYears(t *testing.T) {
	tests := []struct {
		name               string
		year, week         int
		wantPrev, wantNext string
	}{
		{"middle of the year", 2026, 20, "/calendar/week/2026/19", "/calendar/week/2026/21"},
		{"week 52 of a 53-week year", 2026, 52, "/calendar/week/2026/51", "/calendar/week/2026/53"},
		{"week 53", 2026, 53, "/calendar/week/2026/52", "/calendar/week/2027/1"},
		{"week 1 after a 53-week year", 2027, 1, "/calendar/week/2026/53", "/calendar/week/2027/2"},
		{"week 52 of a 52-week year", 2027, 52, "/calendar/week/2027/51", "/calendar/week/2028/1"},
		{"week 1 after a 52-week year", 2028, 1, "/calendar/week/2027/52", "/calendar/week/2028/2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := weekPath(prevWeekYear(tt.year, tt.week), prevWeekNum(tt.year, tt.week)); got != tt.wantPrev {
				t.Errorf("previous = %s, want %s", got, tt.wantPrev)
			}
			if got := weekPath(nextWeekYear(tt.year, tt.week), nextWeekNum(tt.year, tt.week)); got != tt.wantNext {
				t.Errorf("next = %s, want %s", got, tt.wantNext)
			}
		})
	}
}
