package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// BenchmarkSQLiteAutoVacuum measures what auto_vacuum=FULL costs on the two
// commit shapes a mailbox has: adding a batch of rows, and deleting a batch
// (an expunge). The "none" file is built the way an older install's was.
// Compare the two modes of the same shape; run it with -count and look at the
// ratio, not the absolute time.
func BenchmarkSQLiteAutoVacuum(b *testing.B) {
	body := strings.Repeat("x", 300)
	for _, mode := range []string{"full", "none"} {
		for _, shape := range []string{"insert", "delete"} {
			b.Run(fmt.Sprintf("%s/%s", mode, shape), func(b *testing.B) {
				db := benchSQLite(b, mode)
				defer db.Close()
				if _, err := db.Exec("CREATE TABLE m (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
					b.Fatal(err)
				}
				next := 0
				insert := func(n int) {
					tx, err := db.Begin()
					if err != nil {
						b.Fatal(err)
					}
					for range n {
						next++
						if _, err := tx.Exec("INSERT INTO m (id, v) VALUES (?, ?)", next, body); err != nil {
							b.Fatal(err)
						}
					}
					if err := tx.Commit(); err != nil {
						b.Fatal(err)
					}
				}
				const batch = 200
				for b.Loop() {
					switch shape {
					case "insert":
						insert(batch)
					case "delete":
						b.StopTimer()
						insert(batch)
						b.StartTimer()
						if _, err := db.Exec("DELETE FROM m WHERE id > ?", next-batch); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func benchSQLite(b *testing.B, mode string) *sql.DB {
	b.Helper()
	path := filepath.Join(b.TempDir(), "bench.db")
	if mode == "full" {
		db, err := openSQLiteDB(path)
		if err != nil {
			b.Fatal(err)
		}
		return db
	}
	// A file created before auto_vacuum was set: the page size and WAL only.
	pre, err := sql.Open("sqlite", path)
	if err != nil {
		b.Fatal(err)
	}
	pre.SetMaxOpenConns(1)
	for _, stmt := range []string{fmt.Sprintf("PRAGMA page_size=%d", sqliteNewFilePageSize), "PRAGMA journal_mode=WAL"} {
		if _, err := pre.Exec(stmt); err != nil {
			b.Fatal(err)
		}
	}
	if err := pre.Close(); err != nil {
		b.Fatal(err)
	}
	db, err := openSQLiteDB(path)
	if err != nil {
		b.Fatal(err)
	}
	return db
}
