package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/config"
)

func TestBackupForbiddenDirsIncludeWALDir(t *testing.T) {
	base := t.TempDir()
	wal := filepath.Join(base, "wal")
	if err := os.MkdirAll(wal, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Storage.DataDir = filepath.Join(base, "data")
	cfg.Storage.Pebble.WALDir = wal

	dirs := backupForbiddenDirs(cfg, filepath.Join(base, "effective"))
	for _, want := range []string{cfg.Storage.DataDir, filepath.Join(base, "effective"), wal} {
		if !slices.Contains(dirs, want) {
			t.Errorf("forbidden dirs %v lack %s", dirs, want)
		}
	}
	for _, target := range []string{wal, filepath.Join(wal, "backups")} {
		if _, err := backup.ValidateDir(target, true, dirs...); !errors.Is(err, backup.ErrInvalidDir) {
			t.Errorf("backup into %s: err = %v, want ErrInvalidDir", target, err)
		}
	}
	if _, err := os.Stat(filepath.Join(wal, "backups")); err == nil {
		t.Error("a directory was created inside the WAL directory")
	}

	cfg.Storage.Pebble.WALDir = ""
	if _, err := backup.ValidateDir(filepath.Join(base, "bk"), true, backupForbiddenDirs(cfg, "")...); err != nil {
		t.Errorf("an unset WAL dir must not forbid anything else: %v", err)
	}
}
