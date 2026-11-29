package export

import (
	"bytes"
	"io"
	"time"
)

// WriteMboxMessage appends one message to an mboxrd file: a "From " separator
// line carrying the internal date, the message with every line that matches
// ^>*From  prefixed by one more ">", and a blank line.
//
// Lines are written with LF endings (a trailing CR is dropped). That is what
// bongo-import reads back: it splits lines, joins them with CRLF and keeps the
// blank separator, so a CRLF-terminated message returns byte for byte. A
// message with LF endings or no final line terminator returns with CRLF
// endings and a trailing CRLF.
func WriteMboxMessage(w io.Writer, raw []byte, internalDate time.Time) error {
	if _, err := io.WriteString(w, "From MAILER-DAEMON "+internalDate.UTC().Format(time.ANSIC)+"\n"); err != nil {
		return err
	}
	rest := raw
	for len(rest) > 0 {
		var line []byte
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			line, rest = rest, nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		if needsFromQuote(line) {
			if _, err := w.Write([]byte{'>'}); err != nil {
				return err
			}
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
		if _, err := w.Write([]byte{'\n'}); err != nil {
			return err
		}
	}
	_, err := w.Write([]byte{'\n'})
	return err
}

// needsFromQuote reports whether line matches ^>*From .
func needsFromQuote(line []byte) bool {
	i := 0
	for i < len(line) && line[i] == '>' {
		i++
	}
	return bytes.HasPrefix(line[i:], []byte("From "))
}
