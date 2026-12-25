package js_test

import (
	"regexp"
	"testing"
)

// A variable placed in a path must be encoded, or a name with "\" or "?" sends
// the request, with the CSRF header, somewhere else on this site.
func TestScriptsEncodePathVariables(t *testing.T) {
	raw := regexp.MustCompile(`'/[^'\n?]*/' ?\+ ?(\w[\w.]*)`)
	js := readJS(t, "bongo.js")
	n := 0
	for _, m := range raw.FindAllStringSubmatch(js, -1) {
		n++
		if m[1] != "encodeURIComponent" {
			t.Errorf("unencoded path variable: %s", m[0])
		}
	}
	if n == 0 {
		t.Error("no path is built in the scripts: the pattern is out of date")
	}
}
