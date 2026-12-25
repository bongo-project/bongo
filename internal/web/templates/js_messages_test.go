package templates

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// A text that the scripts ask for but the page does not carry shows as
// nothing: the box for a failed action was empty.
func TestEveryScriptMessageIsSentToThePage(t *testing.T) {
	files, err := filepath.Glob("../static/js/*.js")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`\bi18n\(\s*'([^']+)'`)
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllStringSubmatch(string(b), -1) {
			n++
			if !slices.Contains(jsMessageIDs, m[1]) {
				t.Errorf("%s uses %q, which jsMessageIDs lacks", filepath.Base(f), m[1])
			}
		}
	}
	if n < 20 {
		t.Errorf("found %d messages; is the pattern still right?", n)
	}
}
