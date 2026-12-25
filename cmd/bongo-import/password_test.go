package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPass(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(file, []byte("from file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not a terminal, so nobody is asked.
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = null
	t.Cleanup(func() { os.Stdin = old; null.Close() })
	for _, tt := range []struct{ user, flag, file, env, want, wantErr string }{
		{user: "u", flag: "from flag", want: "from flag"},
		{user: "u", file: file, want: "from file"},
		{user: "u", env: "from env", want: "from env"},
		{user: "u", wantErr: "--src-pass-file"},
		{flag: "x", wantErr: "--src-user is required"},
	} {
		t.Setenv("BONGO_IMPORT_SRC_PASS", tt.env)
		pass := tt.flag
		err := readPass("src", "source", tt.user, tt.file, &pass)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%+v: %v", tt, err)
			}
			continue
		}
		if err != nil || pass != tt.want {
			t.Errorf("%+v: %q, %v", tt, pass, err)
		}
	}
}

func TestPasswordFlagsWarn(t *testing.T) {
	for _, f := range []struct{ name, got string }{
		{"dst-pass", rootCmd.PersistentFlags().Lookup("dst-pass").Deprecated},
		{"src-pass", imapCmd.Flags().Lookup("src-pass").Deprecated},
	} {
		if !strings.Contains(f.got, "--"+f.name+"-file") {
			t.Errorf("--%s does not point at the safe way: %q", f.name, f.got)
		}
	}
}
