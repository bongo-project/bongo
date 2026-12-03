package i18n

import (
	"strings"
	"testing"
)

// The select-all labels take their count as %d, which the browser fills in by
// replacing the first %d; the server fills the done and partial replies with
// Sprintf. A translation that changes the number of placeholders shows a wrong
// count or garbles the reply.
func TestSearchSelectAllKeepPlaceholders(t *testing.T) {
	want := map[string]int{
		"search.selectAll":         1,
		"search.selectAllCapped":   1,
		"search.allSelected":       1,
		"search.allSelectedCapped": 1,
		"search.bulkDone":          1,
		"search.bulkPartial":       2,
		"search.confirmDeleteAll":  1,
	}
	for _, l := range AvailableLocales() {
		msgs := loadCatalogue(t, l.Code)
		for key, n := range want {
			if got := strings.Count(msgs[key], "%d"); got != n {
				t.Errorf("%s %s = %q: want %d %%d, found %d", l.Code, key, msgs[key], n, got)
			}
			if strings.Count(msgs[key], "%") != n {
				t.Errorf("%s %s = %q: stray %% character", l.Code, key, msgs[key])
			}
		}
	}
}
