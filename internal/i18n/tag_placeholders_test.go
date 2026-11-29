package i18n

import (
	"strings"
	"testing"
)

// The tag manager fills these labels in the browser by replacing the first
// %s with the tag name, so a translation that drops the placeholder shows the
// same label for every tag.
func TestTagLabelsKeepPlaceholder(t *testing.T) {
	keys := []string{"tag.countTitle", "tag.colourLabel", "tag.editLabel", "tag.deleteLabel"}
	for _, l := range AvailableLocales() {
		locale := l.Code
		msgs := loadCatalogue(t, locale)
		for _, key := range keys {
			if got := strings.Count(msgs[key], "%s"); got != 1 {
				t.Errorf("%s %s = %q: want exactly one %%s, found %d", locale, key, msgs[key], got)
			}
		}
	}
}
