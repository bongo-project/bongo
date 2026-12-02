package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestUserBucket(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{2}$`)
	seen := map[string]bool{}
	for i := range 2000 {
		b := UserBucket(fmt.Sprintf("user-%d", i))
		if !re.MatchString(b) {
			t.Fatalf("bucket %q is not two lower-case hex digits", b)
		}
		if b != UserBucket(fmt.Sprintf("user-%d", i)) {
			t.Fatal("bucket is not deterministic")
		}
		seen[b] = true
	}
	if len(seen) < 200 {
		t.Fatalf("2000 ids landed in only %d of 256 buckets", len(seen))
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}

// plantLegacyUserDB writes a per-user database with one mail row at the
// legacy path, leaving its -wal and -shm beside it as a crash would. The
// database is built in a scratch directory and copied while still open, so the
// WAL holds the row.
func plantLegacyUserDB(t *testing.T, usersDir, id string) {
	t.Helper()
	scratch := t.TempDir()
	src := filepath.Join(scratch, id+".db")
	idx, err := newUserIndex(src, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.IndexMail("g1", "hello", "a@example.test", 100, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src + "-wal"); err != nil {
		t.Fatalf("test setup: no -wal beside the open database: %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		copyFile(t, src+suffix, filepath.Join(usersDir, id+".db"+suffix))
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
}

func mailRows(t *testing.T, idx *UserIndex) int {
	t.Helper()
	var n int
	if err := idx.db.QueryRow("SELECT COUNT(*) FROM maildocument").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestMetadataLegacyUserMovedOnOpen(t *testing.T) {
	dir := t.TempDir()
	m, err := NewMetadataManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	const id = "user-legacy-1"
	plantLegacyUserDB(t, m.usersDir, id)

	idx, release, err := m.acquire(id, false)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer release()
	if n := mailRows(t, idx); n != 1 {
		t.Fatalf("rows after the move = %d, want 1 (the WAL must travel with the database)", n)
	}
	newDB := filepath.Join(m.usersDir, UserBucket(id), id+".db")
	if !exists(newDB) {
		t.Fatal("database not at the bucketed path")
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if exists(filepath.Join(m.usersDir, id+".db"+suffix)) {
			t.Fatalf("legacy %q left behind", suffix)
		}
	}
}

func TestMetadataLegacyUserFoundByReadOnlyAcquire(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	plantLegacyUserDB(t, m.usersDir, "user-ro")
	idx, release, err := m.acquireRead("user-ro")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if idx == nil {
		t.Fatal("read-only acquire reported no database for a legacy user")
	}
	if n := mailRows(t, idx); n != 1 {
		t.Fatalf("rows = %d", n)
	}
	// An unknown user still creates nothing.
	idx2, release2, err := m.acquireRead("user-none")
	if err != nil || idx2 != nil {
		t.Fatalf("unknown user: %v %v", idx2, err)
	}
	release2()
	if exists(filepath.Join(m.usersDir, UserBucket("user-none"))) {
		t.Fatal("read-only acquire of an unknown user created a bucket")
	}
}

func TestMetadataNewUserLandsInBucket(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if err := m.IndexMail("fresh-user", "g", "s", "f", 1, 1); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(m.usersDir, UserBucket("fresh-user"), "fresh-user.db")) {
		t.Fatal("new user's database is not in its bucket")
	}
	if exists(filepath.Join(m.usersDir, "fresh-user.db")) {
		t.Fatal("new user's database created at the legacy path")
	}
}

// TestMetadataMigrationResumes pins crash safety: whatever step the move
// stopped after, the next open finishes it and the row survives.
func TestMetadataMigrationResumes(t *testing.T) {
	steps := []struct {
		name  string
		setup func(t *testing.T, usersDir, id string)
	}{
		{"nothing moved", func(*testing.T, string, string) {}},
		{"wal moved only", func(t *testing.T, usersDir, id string) {
			bucket := filepath.Join(usersDir, UserBucket(id))
			if err := os.MkdirAll(bucket, 0o750); err != nil {
				t.Fatal(err)
			}
			mustRename(t, filepath.Join(usersDir, id+".db-wal"), filepath.Join(bucket, id+".db-wal"))
		}},
		{"wal moved and shm removed", func(t *testing.T, usersDir, id string) {
			bucket := filepath.Join(usersDir, UserBucket(id))
			if err := os.MkdirAll(bucket, 0o750); err != nil {
				t.Fatal(err)
			}
			mustRename(t, filepath.Join(usersDir, id+".db-wal"), filepath.Join(bucket, id+".db-wal"))
			if err := os.Remove(filepath.Join(usersDir, id+".db-shm")); err != nil {
				t.Fatal(err)
			}
		}},
		{"shm removed only", func(t *testing.T, usersDir, id string) {
			if err := os.Remove(filepath.Join(usersDir, id+".db-shm")); err != nil {
				t.Fatal(err)
			}
		}},
		{"all moved", func(t *testing.T, usersDir, id string) {
			bucket := filepath.Join(usersDir, UserBucket(id))
			if err := os.MkdirAll(bucket, 0o750); err != nil {
				t.Fatal(err)
			}
			mustRename(t, filepath.Join(usersDir, id+".db-wal"), filepath.Join(bucket, id+".db-wal"))
			_ = os.Remove(filepath.Join(usersDir, id+".db-shm"))
			mustRename(t, filepath.Join(usersDir, id+".db"), filepath.Join(bucket, id+".db"))
		}},
	}
	for _, tt := range steps {
		t.Run(tt.name, func(t *testing.T) {
			m, err := NewMetadataManager(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = m.Close() })
			const id = "user-resume"
			plantLegacyUserDB(t, m.usersDir, id)
			tt.setup(t, m.usersDir, id)
			idx, release, err := m.acquire(id, false)
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			defer release()
			if n := mailRows(t, idx); n != 1 {
				t.Fatalf("rows = %d, want 1", n)
			}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if exists(filepath.Join(m.usersDir, id+".db"+suffix)) {
					t.Fatalf("legacy %q left behind", suffix)
				}
			}
		})
	}
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataBothLocationsKeepsBucketedCopy(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	const id = "user-both"
	// The bucketed copy has two rows, the legacy copy one.
	bucket := filepath.Join(m.usersDir, UserBucket(id))
	if err := os.MkdirAll(bucket, 0o750); err != nil {
		t.Fatal(err)
	}
	idx, err := newUserIndex(filepath.Join(bucket, id+".db"), id)
	if err != nil {
		t.Fatal(err)
	}
	_ = idx.IndexMail("g1", "a", "x", 1, 1)
	_ = idx.IndexMail("g2", "b", "x", 2, 1)
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	plantLegacyUserDB(t, m.usersDir, id)

	got, release, err := m.acquire(id, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if n := mailRows(t, got); n != 2 {
		t.Fatalf("rows = %d, want the bucketed copy's 2", n)
	}
	if !exists(filepath.Join(m.usersDir, id+".db")) {
		t.Fatal("the legacy copy was deleted; nothing may be deleted in a conflict")
	}
}

func TestMetadataDeleteUserRemovesBothLayouts(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	const id = "user-del"
	plantLegacyUserDB(t, m.usersDir, id)
	bucket := filepath.Join(m.usersDir, UserBucket(id))
	if err := os.MkdirAll(bucket, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.WriteFile(filepath.Join(bucket, id+".db"+suffix), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.DeleteUser(id); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{m.usersDir, bucket} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if p := filepath.Join(dir, id+".db"+suffix); exists(p) {
				t.Fatalf("%s survived DeleteUser", p)
			}
		}
	}
}

func TestMetadataMigrateUserFilesBackgroundPass(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	ids := []string{"u-bg-1", "u-bg-2", "u-bg-3"}
	for _, id := range ids {
		plantLegacyUserDB(t, m.usersDir, id)
	}
	// An open user is already at the bucketed path; a conflicting legacy copy
	// planted afterwards must be left alone and counted as a conflict.
	_, release, err := m.acquire("u-bg-3", false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	plantLegacyUserDB(t, m.usersDir, "u-bg-3")

	opened := m.OpenedTotal()
	moved, conflicts, err := m.MigrateUserFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if moved != 2 || conflicts != 1 {
		t.Fatalf("moved %d conflicts %d, want 2 and 1", moved, conflicts)
	}
	if m.OpenedTotal() != opened {
		t.Fatal("the background pass opened databases")
	}
	for _, id := range ids[:2] {
		if exists(filepath.Join(m.usersDir, id+".db")) || !exists(filepath.Join(m.usersDir, UserBucket(id), id+".db")) {
			t.Fatalf("%s not moved", id)
		}
	}
	if !exists(filepath.Join(m.usersDir, "u-bg-3.db")) {
		t.Fatal("pass touched the open user's legacy copy")
	}
	// A conflict is not work left: the bucketed copy is the one in use, so the
	// pass is complete and cache misses stop looking at the legacy path.
	if !m.legacyGone.Load() {
		t.Fatal("a pass that left only a conflict must record that nothing remains to move")
	}
}

func TestMetadataMigrateUserFilesCompletes(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	plantLegacyUserDB(t, m.usersDir, "u-done")
	if moved, conflicts, err := m.MigrateUserFiles(context.Background()); err != nil || moved != 1 || conflicts != 0 {
		t.Fatalf("pass: moved %d conflicts %d err %v", moved, conflicts, err)
	}
	if !m.legacyGone.Load() {
		t.Fatal("a clean pass must record that no legacy files remain")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m2, _ := NewMetadataManager(t.TempDir())
	t.Cleanup(func() { _ = m2.Close() })
	plantLegacyUserDB(t, m2.usersDir, "u-cancel")
	if _, _, err := m2.MigrateUserFiles(ctx); err == nil {
		t.Fatal("cancelled pass returned nil")
	}
	if m2.legacyGone.Load() {
		t.Fatal("legacyGone set by a cancelled pass")
	}
}

// --- search ---

func indexOne(t *testing.T, sm *SearchManager, user string) {
	t.Helper()
	if err := sm.IndexMail(user, "guid-1", "quarterly report", "a@example.test", nil, "numbers", 1, false, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSearchNewUserLandsInBucket(t *testing.T) {
	sm, err := NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	indexOne(t, sm, "s-fresh")
	if !exists(filepath.Join(sm.usersDir, UserBucket("s-fresh"))) {
		t.Fatal("index not under its bucket")
	}
	if exists(filepath.Join(sm.usersDir, "s-fresh")) {
		t.Fatal("index created at the legacy path")
	}
}

func TestSearchLegacyUserMovedOnOpen(t *testing.T) {
	dir := t.TempDir()
	sm, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	indexOne(t, sm, "s-legacy")
	if err := sm.Close(); err != nil {
		t.Fatal(err)
	}
	// Put the index back where the old layout kept it.
	usersDir := filepath.Join(dir, "search", "users")
	bucket := filepath.Join(usersDir, UserBucket("s-legacy"))
	mustRename(t, filepath.Join(bucket, "s-legacy"), filepath.Join(usersDir, "s-legacy"))
	if err := os.Remove(bucket); err != nil {
		t.Fatal(err)
	}

	sm2, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm2.Close() })
	// A read-only call must find it too.
	res, err := sm2.Search("s-legacy", "quarterly", 10)
	if err != nil || len(res) != 1 {
		t.Fatalf("search = %v %v", res, err)
	}
	if exists(filepath.Join(usersDir, "s-legacy")) || !exists(filepath.Join(bucket, "s-legacy")) {
		t.Fatal("index not moved to its bucket")
	}
}

func TestSearchDeleteUserRemovesBothLayouts(t *testing.T) {
	dir := t.TempDir()
	sm, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	indexOne(t, sm, "s-del")
	legacy := filepath.Join(sm.usersDir, "s-del")
	if err := os.MkdirAll(legacy, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := sm.DeleteUser("s-del"); err != nil {
		t.Fatal(err)
	}
	if exists(legacy) || exists(filepath.Join(sm.usersDir, UserBucket("s-del"), "s-del")) {
		t.Fatal("an index directory survived DeleteUser")
	}
}

func TestSearchMigrateUserFilesBackgroundPass(t *testing.T) {
	dir := t.TempDir()
	sm, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	for _, id := range []string{"s-bg-1", "s-bg-2"} {
		if err := os.MkdirAll(filepath.Join(sm.usersDir, id), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	moved, conflicts, err := sm.MigrateUserFiles(context.Background())
	if err != nil || moved != 2 || conflicts != 0 {
		t.Fatalf("pass = %d %d %v", moved, conflicts, err)
	}
	for _, id := range []string{"s-bg-1", "s-bg-2"} {
		if !exists(filepath.Join(sm.usersDir, UserBucket(id), id)) {
			t.Fatalf("%s not moved", id)
		}
	}
}

// A two-hex directory under users/ is a bucket, never a legacy user, so the
// pass must not try to move it into itself.
func TestSearchMigrateIgnoresBucketDirs(t *testing.T) {
	sm, err := NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	indexOne(t, sm, "s-bucket")
	moved, conflicts, err := sm.MigrateUserFiles(context.Background())
	if err != nil || moved != 0 || conflicts != 0 {
		t.Fatalf("pass = %d %d %v", moved, conflicts, err)
	}
}

// The mapping-version helpers read usersDir with os.ReadDir and rename the
// whole directory; both must keep working with bucket directories inside.
func TestSearchMappingHelpersWithBuckets(t *testing.T) {
	dir := t.TempDir()
	sm, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	indexOne(t, sm, "s-map")
	if err := sm.Close(); err != nil {
		t.Fatal(err)
	}
	// Forget the recorded version: a directory holding bucketed indexes and no
	// file is an old install and must stay stale.
	if err := os.Remove(filepath.Join(dir, "search", "mapping_version")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "search", "*version*"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
	sm2, err := NewSearchManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm2.Close() })
	if !sm2.MappingStale() {
		t.Fatal("bucketed indexes with no version file must read as stale")
	}
	if err := sm2.ResetUserIndexes(); err != nil {
		t.Fatalf("ResetUserIndexes: %v", err)
	}
	res, err := sm2.Search("s-map", "quarterly", 10)
	if err != nil || len(res) != 0 {
		t.Fatalf("after reset: %v %v", res, err)
	}
	if !exists(sm2.usersDir) {
		t.Fatal("users directory missing after reset")
	}
}

// A closed user found in both layouts is a conflict, not work: the pass
// counts it, leaves both copies, ends without error and marks the legacy path
// done, and a second pass finds the same single conflict and moves nothing.
func TestMetadataMigrateUserFilesConflictIsNotWork(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	const id = "u-conflict"
	bucket := filepath.Join(m.usersDir, UserBucket(id))
	if err := os.MkdirAll(bucket, 0o750); err != nil {
		t.Fatal(err)
	}
	plantLegacyUserDB(t, bucket, id)
	plantLegacyUserDB(t, m.usersDir, id)

	for pass := 1; pass <= 2; pass++ {
		moved, conflicts, err := m.MigrateUserFiles(context.Background())
		if err != nil || moved != 0 || conflicts != 1 {
			t.Fatalf("pass %d = moved %d conflicts %d err %v, want 0 1 nil", pass, moved, conflicts, err)
		}
		if !m.legacyGone.Load() {
			t.Fatalf("pass %d left legacyGone unset with only a conflict left", pass)
		}
		m.legacyGone.Store(false) // the next pass must inspect the files again
	}
	if !exists(filepath.Join(m.usersDir, id+".db")) || !exists(filepath.Join(m.usersDir, UserBucket(id), id+".db")) {
		t.Fatal("a conflict pass deleted or moved a copy")
	}
}

func TestSearchMigrateUserFilesConflictIsNotWork(t *testing.T) {
	sm, err := NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	const id = "s-conflict"
	for _, d := range []string{filepath.Join(sm.usersDir, id), filepath.Join(sm.usersDir, UserBucket(id), id)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	moved, conflicts, err := sm.MigrateUserFiles(context.Background())
	if err != nil || moved != 0 || conflicts != 1 {
		t.Fatalf("pass = moved %d conflicts %d err %v, want 0 1 nil", moved, conflicts, err)
	}
	if !sm.legacyGone.Load() {
		t.Fatal("a pass with only a conflict left must record that nothing remains to move")
	}
	if !exists(filepath.Join(sm.usersDir, id)) {
		t.Fatal("the legacy copy was touched")
	}
}

// The conflict warning is once per kind: a SQLite conflict must not silence
// the search one, or the reverse.
func TestLayoutConflictWarnsOncePerKind(t *testing.T) {
	var buf lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		layoutConflictWarnedSQLite.Store(false)
		layoutConflictWarnedSearch.Store(false)
	})
	layoutConflictWarnedSQLite.Store(false)
	layoutConflictWarnedSearch.Store(false)

	for range 3 {
		warnLayoutConflict(layoutKindSQLite)
		warnLayoutConflict(layoutKindSearch)
	}
	out := buf.String()
	if n := strings.Count(out, "kind=sqlite"); n != 1 {
		t.Fatalf("sqlite warnings = %d, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "kind=search"); n != 1 {
		t.Fatalf("search warnings = %d, want 1:\n%s", n, out)
	}
}
