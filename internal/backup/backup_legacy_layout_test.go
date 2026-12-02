package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// moveBlobsToLegacyPaths puts every blob of the data directory back at the
// one-level path an install from before the two-level fan-out used.
func moveBlobsToLegacyPaths(t *testing.T, dataDir string) int {
	t.Helper()
	root := filepath.Join(dataDir, "blobs")
	moved := 0
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || len(d.Name()) != 64 {
			return err
		}
		// {root}/{aa}/{bb}/{hash} -> {root}/{aa}/{hash}
		dst := filepath.Join(root, d.Name()[:2], d.Name())
		if p == dst {
			return nil
		}
		moved++
		return os.Rename(p, dst)
	})
	if err != nil {
		t.Fatal(err)
	}
	return moved
}

// A backup of an account whose blobs still sit at the legacy path copies all
// of them, and writes the backup format's own path, not the data layout's.
func TestBackupFollowsLegacyBlobLayout(t *testing.T) {
	e := newEnv(t)
	moved := moveBlobsToLegacyPaths(t, e.data)
	if moved == 0 {
		t.Fatal("test setup moved no blobs")
	}
	m, err := e.runner.Run(context.Background(), e.dir, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if m.BlobsMissing != 0 || m.BlobsCorrupt != 0 || m.BlobsCopied == 0 {
		t.Fatalf("manifest: %+v", m)
	}
	// The format path is {aa}/{hash}, whatever the data directory holds.
	for _, h := range e.runnerBlobHashes(t) {
		if _, err := os.Stat(filepath.Join(e.dir, "blobs", h[:2], h)); err != nil {
			t.Fatalf("backup is missing blob at the format path: %v", err)
		}
	}
}

// runnerBlobHashes lists the hashes the last backup wrote.
func (e *env) runnerBlobHashes(t *testing.T) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(filepath.Join(e.dir, "blobs"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || len(d.Name()) != 64 {
			return err
		}
		out = append(out, d.Name())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("backup wrote no blobs")
	}
	return out
}
