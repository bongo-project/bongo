package greylist

import (
	"net"
	"testing"
)

// A table that is switched off passes every message and records nothing, so
// it can sit in front of RCPT on every node while greylisting is off.
func TestSettingsEnabledSwitch(t *testing.T) {
	tb, _ := newTestTable(1000)
	ip := net.ParseIP("203.0.113.5")

	off := testSettings
	off.Enabled = false
	tb.SetSettings(off)
	if !tb.Check(ip, "a@x.example", "b@y.example") {
		t.Fatal("a disabled table deferred a message")
	}
	if tb.Len() != 0 {
		t.Errorf("a disabled table recorded %d entries", tb.Len())
	}

	tb.SetSettings(testSettings)
	if tb.Check(ip, "a@x.example", "b@y.example") {
		t.Error("an enabled table passed a new triplet")
	}
	if tb.Len() == 0 {
		t.Error("an enabled table recorded nothing")
	}

	// Switching off again passes at once, even for a known pending triplet.
	tb.SetSettings(off)
	if !tb.Check(ip, "a@x.example", "b@y.example") {
		t.Error("switching greylisting off did not take effect")
	}
}
