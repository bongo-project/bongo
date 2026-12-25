package importer

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// OpenRegular opens a file for import and refuses anything that is not a
// regular file. A directory to import often comes from somebody else, and a
// symbolic link in it would import another file of the person running the tool.
func OpenRegular(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, fmt.Errorf("%s changed while it was opened", path)
	}
	return f, nil
}

func readRegular(path string) ([]byte, error) {
	f, err := OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// IsRealDir reports whether path is a directory and not a link to one.
func IsRealDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}
