// Package clitest holds the check that the two command-line programs share.
package clitest

import (
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// StableFlags checks that every "command --flag type" line of
// testdata/stable-flags.txt still exists under root. The file lists what the 1.x
// promise covers (docs/compatibility.md, "Command line"). Lines may be added;
// none is removed or changed before 2.0, because scripts use them.
func StableFlags(t *testing.T, root *cobra.Command) {
	t.Helper()
	raw, err := os.ReadFile("testdata/stable-flags.txt")
	if err != nil {
		t.Fatal(err)
	}
	current := map[string]bool{}
	for _, l := range commandFlags(root) {
		current[l] = true
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 10 {
		t.Fatalf("only %d flags listed", len(lines))
	}
	for _, l := range lines {
		if !current[l] {
			t.Errorf("stable flag changed or gone: %s", l)
		}
	}
}

// commandFlags returns "command --flag[/-shorthand] type" for every visible
// command, its own and inherited flags.
func commandFlags(c *cobra.Command) []string {
	if c.Hidden || c.Name() == "help" || c.Name() == "completion" {
		return nil
	}
	var out []string
	add := func(f *pflag.Flag) {
		if f.Hidden || f.Name == "help" || f.Name == "version" {
			return
		}
		l := c.CommandPath() + " --" + f.Name
		if f.Shorthand != "" {
			l += "/-" + f.Shorthand
		}
		out = append(out, l+" "+f.Value.Type())
	}
	c.LocalFlags().VisitAll(add)
	c.InheritedFlags().VisitAll(add)
	for _, sub := range c.Commands() {
		out = append(out, commandFlags(sub)...)
	}
	return out
}
