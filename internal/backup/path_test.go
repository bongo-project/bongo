package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateDir(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	if err := os.MkdirAll(filepath.Join(data, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(data, filepath.Join(base, "link-to-data")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "data2"), 0o700); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		dir     string
		wantErr bool
	}{
		{"relative", "backups", true},
		{"empty", "", true},
		{"dotdot", base + "/x/../y", true},
		{"trailing slash", base + "/ok/", true},
		{"data dir itself", data, true},
		{"inside data dir", filepath.Join(data, "sub"), true},
		{"missing inside data dir", filepath.Join(data, "new", "deeper"), true},
		{"symlink to data dir", filepath.Join(base, "link-to-data"), true},
		{"below symlink to data dir", filepath.Join(base, "link-to-data", "sub"), true},
		{"existing file", file, true},
		{"sibling with shared name prefix", filepath.Join(base, "data2"), false},
		{"creatable", filepath.Join(base, "new", "backups"), false},
		{"existing", base, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateDir(tt.dir, true, data)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("accepted %q as %q", tt.dir, got)
				}
				if tt.dir != "" && !errors.Is(err, ErrInvalidDir) && tt.name != "existing file" {
					t.Fatalf("err = %v, want ErrInvalidDir", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !filepath.IsAbs(got) {
				t.Fatalf("resolved path %q not absolute", got)
			}
		})
	}

	// Nothing may have been created inside the forbidden directory.
	if _, err := os.Stat(filepath.Join(data, "new")); err == nil {
		t.Error("a directory was created inside the data directory before it was judged")
	}
}

func TestValidateDirDoesNotCreateWhenAsked(t *testing.T) {
	d := filepath.Join(t.TempDir(), "absent")
	if _, err := ValidateDir(d, false); err == nil {
		t.Fatal("missing directory accepted without create")
	}
	if _, err := os.Stat(d); err == nil {
		t.Fatal("directory created")
	}
}

func TestOpenTreeRefusesPlantedEntries(t *testing.T) {
	for _, name := range []string{blobsDir, usersDir} {
		t.Run(name+" is a file", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := openTree(mustResolve(t, dir), true); !errors.Is(err, ErrInvalidDir) {
				t.Fatalf("err = %v", err)
			}
		})
		t.Run(name+" is a symlink", func(t *testing.T) {
			dir := t.TempDir()
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			if _, err := openTree(mustResolve(t, dir), true); !errors.Is(err, ErrInvalidDir) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestSymlinkInsideTreeCannotEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	tr, err := openTree(mustResolve(t, dir), true)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	// A blob directory replaced by a symlink to somewhere else.
	h := "ab" + strings.Repeat("c", 62)
	if err := os.Symlink(outside, filepath.Join(dir, blobsDir, "ab")); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.copyBlob(fakeBlobs{}, h); err == nil {
		t.Fatal("copy through a planted symlink succeeded")
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 0 {
		t.Fatalf("wrote outside the tree: %v", entries)
	}
}

func TestWithin(t *testing.T) {
	tests := []struct {
		parent, child string
		want          bool
	}{
		{"/data", "/data", true},
		{"/data", "/data/x/y", true},
		{"/data", "/data2", false},
		{"/data", "/", false},
		{"/data/a", "/data", false},
	}
	for _, tt := range tests {
		if got := within(tt.parent, tt.child); got != tt.want {
			t.Errorf("within(%q, %q) = %v", tt.parent, tt.child, got)
		}
	}
}
