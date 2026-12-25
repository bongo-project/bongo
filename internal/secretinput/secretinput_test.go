package secretinput

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSourceRead(t *testing.T) {
	const env = "BONGO_TEST_SECRETINPUT"
	dir := t.TempDir()
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tt := range []struct {
		name, value, file, env string
		want, wantErr          string
	}{
		{name: "nothing"},
		{name: "flag before environment", value: "flag", env: "env", want: "flag"},
		{name: "file before environment", file: file("a", "from file\n"), env: "env", want: "from file"},
		{name: "environment", env: "env", want: "env"},
		{name: "spaces are part of it, the line end is not", file: file("b", " a b \r\nsecond"), want: " a b "},
		{name: "no line end", file: file("c", "x"), want: "x"},
		{name: "flag and file", value: "flag", file: file("d", "x"), wantErr: "cannot be used together"},
		{name: "empty file is not an empty secret", file: file("e", "\n"), env: "env", wantErr: "empty"},
		{name: "missing file is not skipped", file: filepath.Join(dir, "none"), env: "env", wantErr: "--pw-file"},
		{name: "endless line", file: file("f", strings.Repeat("x", maxLen+1)), wantErr: "too long"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(env, tt.env)
			got, err := Source{Name: "pw", Value: tt.value, File: tt.file, Env: env}.Read()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || got != "" {
					t.Fatalf("got %q, %v; want an error with %q", got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// Two secrets can be piped in, one per line, and without a terminal nobody is
// asked.
func TestSourceReadStdin(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; r.Close() })
	if _, err := w.WriteString("one\ntwo\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	for _, want := range []string{"one", "two"} {
		if got, err := (Source{Name: "pw", File: "-"}).Read(); err != nil || got != want {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	}
	if got, err := (Source{Name: "pw", Prompt: "Password"}).Read(); err != nil || got != "" {
		t.Errorf("without a terminal: %q, %v", got, err)
	}
}
