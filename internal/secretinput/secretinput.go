// Package secretinput reads passwords and other secrets for the command line
// tools from a file, standard input, the environment or a prompt. A command
// line argument is the one place that does not keep a secret: every account on
// the computer can read the arguments of a running program.
package secretinput

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/term"
)

// maxLen bounds the line that holds the secret.
const maxLen = 64 << 10

// Source is where one secret may come from.
type Source struct {
	// Name is the flag without dashes, such as "dst-pass"; the file flag is
	// Name + "-file".
	Name string
	// Value is the flag's own value and File the value of the file flag; "-"
	// is standard input. At most one of the two may be set.
	Value, File string
	// Env is the environment variable read when neither is set.
	Env string
	// Prompt is the question asked when nothing else gave the secret and
	// standard input is a terminal. Empty never asks.
	Prompt string
	// Confirm asks twice, for a new password.
	Confirm bool
}

// Read returns the secret, or "" when no source has one.
func (s Source) Read() (string, error) {
	switch {
	case s.Value != "" && s.File != "":
		return "", fmt.Errorf("--%s and --%s-file cannot be used together", s.Name, s.Name)
	case s.Value != "":
		return s.Value, nil
	case s.File != "":
		v, err := readFile(s.File)
		if err != nil {
			return "", fmt.Errorf("--%s-file: %w", s.Name, err)
		}
		return v, nil
	}
	if v := os.Getenv(s.Env); s.Env != "" && v != "" {
		return v, nil
	}
	if s.Prompt == "" || !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", nil
	}
	v, err := ask(s.Prompt)
	if err != nil || !s.Confirm {
		return v, err
	}
	again, err := ask(s.Prompt + " (again)")
	if err != nil {
		return "", err
	}
	if v != again {
		return "", errors.New("the two entries differ")
	}
	return v, nil
}

func ask(prompt string) (string, error) {
	fmt.Fprintf(os.Stderr, "%s: ", prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", prompt, err)
	}
	return string(b), nil
}

func readFile(path string) (string, error) {
	if path == "-" {
		return readLine(os.Stdin)
	}
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readLine(f)
}

// readLine returns the first line of r without its line end. It takes one byte
// at a time, so that what follows on standard input is left for the next
// reader.
func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			if line = append(line, b[0]); len(line) > maxLen {
				return "", errors.New("the first line is too long for a secret")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		return "", errors.New("the first line is empty")
	}
	return string(line), nil
}
