package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const escapeText = "a\x1b]0;x\x07\x1b[2Jb\u009b\r\n"

// Stored names reach the operator's terminal without control characters.
func TestDirectoryTableDropsControlCharacters(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	if err := printDirectory(cmd, &directoryOpts{}, []string{escapeText}, false, []string{"NAME", "X"},
		func(s string) []string { return []string{s, s} }); err != nil {
		t.Fatal(err)
	}
	assertPrintable(t, out.String(), 2)
}

// So do the headers of a message, which its sender chose.
func TestDanglingRecordsDropControlCharacters(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	printDanglingRecords([]danglingMailRecord{{
		UserID: "u1", Subject: escapeText, From: escapeText, Mailboxes: []danglingMailboxRef{{Mailbox: escapeText, UID: 1}},
	}})
	os.Stdout = stdout
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	assertPrintable(t, string(out), 8)
}

func assertPrintable(t *testing.T, out string, lines int) {
	t.Helper()
	if strings.ContainsAny(out, "\x1b\x07\r\u009b") || !strings.Contains(out, "b") {
		t.Errorf("output holds control characters: %q", out)
	}
	if n := strings.Count(out, "\n"); n != lines {
		t.Errorf("lines = %d, want %d: %q", n, lines, out)
	}
}
