package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func pragmaInt(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var v int
	if err := db.QueryRow("PRAGMA " + name).Scan(&v); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return v
}

func TestNewSQLiteFileAutoVacuumFull(t *testing.T) {
	db, err := openSQLiteDB(filepath.Join(t.TempDir(), "new.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := pragmaInt(t, db, "auto_vacuum"); got != 1 {
		t.Fatalf("auto_vacuum = %d, want 1 (FULL)", got)
	}
}

func TestSQLiteDeleteShrinksFile(t *testing.T) {
	db, err := openSQLiteDB(filepath.Join(t.TempDir(), "shrink.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	filler := strings.Repeat("x", 200)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for range 5000 {
		if _, err := tx.Exec("INSERT INTO t (v) VALUES (?)", filler); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	full := pragmaInt(t, db, "page_count")
	if _, err := db.Exec("DELETE FROM t"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	after := pragmaInt(t, db, "page_count")
	// Ratio only: the exact page count differs between page sizes.
	if after*4 > full {
		t.Fatalf("page_count %d after delete, %d before: file did not shrink", after, full)
	}
}

func TestExistingSQLiteFileKeepsAutoVacuumNone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old.SetMaxOpenConns(1)
	if _, err := old.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("CREATE TABLE t (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openSQLiteDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := pragmaInt(t, db, "auto_vacuum"); got != 0 {
		t.Fatalf("auto_vacuum = %d, want 0: an existing file must open unchanged", got)
	}
}
