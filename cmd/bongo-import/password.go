package main

import (
	"fmt"
	"strings"

	"github.com/spf13/pflag"

	"github.com/bongo-project/bongo/internal/secretinput"
)

// passEnv is the environment variable with the password of side "dst" or
// "src".
func passEnv(side string) string { return "BONGO_IMPORT_" + strings.ToUpper(side) + "_PASS" }

// addPassFlags adds the password flags of one side. The flag that takes the
// password itself still works, but hidden and with a warning: every account on
// the computer can read it for as long as the import runs.
func addPassFlags(fs *pflag.FlagSet, side, label string, pass, file *string) {
	name := side + "-pass"
	fs.StringVar(file, name+"-file", "", label+" password: a file, or - for standard input (default: "+passEnv(side)+", else ask)")
	fs.StringVar(pass, name, "", label+" password")
	if err := fs.MarkDeprecated(name, "every account on this computer can read it while the import runs; leave it out to be asked, or use --"+name+"-file or "+passEnv(side)); err != nil {
		panic(err)
	}
}

func readDstPass() error {
	return readPass("dst", "destination", dstUser, dstPassFile, &dstPass)
}

// readPass sets pass from the flag, the file, the environment or a prompt.
func readPass(side, label, user, file string, pass *string) error {
	if user == "" {
		return fmt.Errorf("--%s-user is required", side)
	}
	name := side + "-pass"
	v, err := secretinput.Source{
		Name: name, Value: *pass, File: file, Env: passEnv(side),
		Prompt: "Password for " + user + " (" + label + ")",
	}.Read()
	if err != nil {
		return err
	}
	if v == "" {
		return fmt.Errorf("no %s password: use --%s-file or %s, or run the command in a terminal to be asked", label, name, passEnv(side))
	}
	*pass = v
	return nil
}
