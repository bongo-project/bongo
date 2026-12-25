package store

import (
	"strings"
	"testing"
)

func TestValidObjectName(t *testing.T) {
	for name, want := range map[string]bool{
		"6F1C-ABCD": true, "abc_def@google.com": true, "a b.c": true, "50%25?x#y": true, "ä": true, strings.Repeat("a", 255): true,
		"": false, ".": false, "..": false, `..\pub`: false, "a/b": false, "a\nb": false, "a\x7f": false, "\xff": false, strings.Repeat("a", 256): false,
	} {
		if got := ValidObjectName(name); got != want {
			t.Errorf("ValidObjectName(%.20q) = %v", name, got)
		}
	}
}
