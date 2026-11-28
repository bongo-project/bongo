package attpolicy

import (
	"strings"
	"testing"
)

// headerBytes is the walker's header total for raw.
func headerBytes(t *testing.T, raw []byte) int {
	t.Helper()
	w := &walker{raw: raw, pol: defaultPolicy(), eol: detectEOL(raw)}
	w.entity(0, len(raw), 1, true)
	if w.complex {
		t.Fatal("walker refused the message")
	}
	return w.hdrBytes
}

// A rewrite that does not hold up under a second walk is quarantined, never
// stored. Here the notice's headers are longer than the stripped part's, so a
// message whose headers sit exactly at the total limit becomes too complex
// once rewritten.
func TestStripRewriteNotVerifiedQuarantines(t *testing.T) {
	const pads = 5
	build := func(total int) []byte {
		parts := make([]string, 0, pads+1)
		for i := range pads {
			n := total / pads
			if i == 0 {
				n += total % pads
			}
			parts = append(parts, "Content-Type: text/plain\r\nX-Pad: "+strings.Repeat("a", n)+"\r\n\r\nhello")
		}
		parts = append(parts, attach(`Content-Disposition: attachment; filename="a.exe"`))
		return []byte(multi(parts...))
	}

	base := build(0)
	before := headerBytes(t, base)
	res := Evaluate(base, defaultPolicy(), true, testNotice)
	if res.Out == nil {
		t.Fatalf("positive control: unpadded message not stripped: %+v", res)
	}
	delta := headerBytes(t, res.Out) - before
	if delta <= 0 {
		t.Fatalf("notice headers are not longer than the stripped part's (delta %d); the test needs another way to fail the second walk", delta)
	}

	// Just inside the limit after the rewrite: stripped.
	if res := Evaluate(build(maxTotalHeaderBytes-before-delta), defaultPolicy(), true, testNotice); res.Out == nil || res.Quarantine {
		t.Fatalf("control at the limit after rewrite: %+v", res.Reason)
	}
	// At the limit before the rewrite, over it after: quarantined, nothing stored.
	res = Evaluate(build(maxTotalHeaderBytes-before), defaultPolicy(), true, testNotice)
	if !res.Quarantine || res.Reason != ReasonUnchecked || res.Out != nil {
		t.Fatalf("quarantine=%v reason=%q out=%d bytes, want an unchecked quarantine and no output", res.Quarantine, res.Reason, len(res.Out))
	}
}
