package store

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxObjectNameLen bounds a client-chosen object name in bytes. It becomes part
// of a Pebble key.
const maxObjectNameLen = 255

// ValidObjectName reports whether a name a CalDAV or CardDAV client chose for a
// new object can be its guid. The guid is used in web addresses, where it is
// escaped; "." and ".." cannot be, because a browser removes even %2E. A
// backslash or a control character is never part of a real client's name.
func ValidObjectName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		len(name) <= maxObjectNameLen &&
		utf8.ValidString(name) &&
		!strings.ContainsFunc(name, func(r rune) bool { return r == '\\' || r == '/' || unicode.IsControl(r) })
}
