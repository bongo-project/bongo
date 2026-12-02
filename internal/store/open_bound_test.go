package store

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// userN returns a valid user id.
func userN(i int) string { return fmt.Sprintf("user%04d", i) }

// TestEvictedIndexInUse pins that a database one caller is using is never
// closed by another caller's open. Before pinning, OpenUser returned a bare
// pointer and the eviction closed it ("sql: database is closed").
func TestEvictedIndexInUse(t *testing.T) {
	m := newTestManager(t, WithMaxOpen(2))

	held, release, err := m.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}

	// Two more users: u2 fills the cache, u3 must evict u2 (u1 is pinned).
	for _, u := range []string{"u2", "u3"} {
		if _, err := m.OpenUser(u); err != nil {
			t.Fatalf("open %s: %v", u, err)
		}
	}
	if _, err := held.QueryByTag("x"); err != nil {
		t.Fatalf("pinned index used after other opens: %v", err)
	}
	release()
	if got := m.OpenCount(); got > 2 {
		t.Fatalf("OpenCount = %d, want <= 2", got)
	}
	if got := m.PeakOpen(); got > 2 {
		t.Fatalf("PeakOpen = %d, want <= 2", got)
	}
}

func TestEvictedSearchIndexInUse(t *testing.T) {
	sm := newTestSearchManager(t)
	sm.maxOpen = 2

	held, release, err := sm.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"u2", "u3"} {
		if err := sm.IndexMail(u, "g", "s", "f", nil, "b", 1, false, nil); err != nil {
			t.Fatalf("index %s: %v", u, err)
		}
	}
	if err := held.Index("g", MailDocument{Subject: "x"}); err != nil {
		t.Fatalf("pinned search index used after other opens: %v", err)
	}
	release()
	if got := sm.PeakOpen(); got > 2 {
		t.Fatalf("PeakOpen = %d, want <= 2", got)
	}
}

// TestPinnedFullCacheWaits pins that an open at the cap with every entry
// pinned waits for a release instead of exceeding the cap or erroring.
func TestPinnedFullCacheWaits(t *testing.T) {
	m := newTestManager(t, WithMaxOpen(1))
	_, release, err := m.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.OpenUser("u2")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("open returned while the only slot was pinned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("open did not proceed after release")
	}
	if got := m.PeakOpen(); got != 1 {
		t.Fatalf("PeakOpen = %d, want 1", got)
	}
}

func TestPeakOpenNeverExceedsCap(t *testing.T) {
	for _, limit := range []int{1, 3, 8} {
		t.Run(fmt.Sprintf("metadata/cap%d", limit), func(t *testing.T) {
			m := newTestManager(t, WithMaxOpen(limit))
			users := 5 * limit
			var wg sync.WaitGroup
			errs := make(chan error, 64)
			for g := range 2 {
				wg.Add(2)
				go func() { // foreground
					defer wg.Done()
					for i := range users {
						u := userN((i*3 + g) % users)
						if _, err := m.QueryByTag(u, "x"); err != nil {
							errs <- err
							return
						}
					}
				}()
				go func() { // background
					defer wg.Done()
					for i := range users {
						idx, release, err := m.Borrow(userN((i*5 + g) % users))
						if err != nil {
							errs <- err
							return
						}
						_, err = idx.QueryByTag("x")
						release()
						if err != nil {
							errs <- err
							return
						}
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatal(err)
			}
			if got := m.PeakOpen(); got > limit {
				t.Errorf("PeakOpen = %d, want <= %d", got, limit)
			}
			if got := m.OpenCount(); got > limit {
				t.Errorf("OpenCount = %d, want <= %d", got, limit)
			}
			assertNoPins(t, m)
		})
		t.Run(fmt.Sprintf("search/cap%d", limit), func(t *testing.T) {
			sm := newTestSearchManager(t)
			sm.maxOpen = limit
			users := 5 * limit
			var wg sync.WaitGroup
			errs := make(chan error, 64)
			for g := range 3 {
				wg.Add(2)
				go func() {
					defer wg.Done()
					for i := range users {
						u := userN((i*3 + g) % users)
						if err := sm.IndexMail(u, fmt.Sprintf("g%d-%d", g, i), "s", "f", nil, "b", 1, false, nil); err != nil {
							errs <- err
							return
						}
					}
				}()
				go func() {
					defer wg.Done()
					for i := range users {
						b, release, err := sm.BorrowMail(userN((i*5 + g) % users))
						if err != nil {
							errs <- err
							return
						}
						err = b.IndexMail(fmt.Sprintf("b%d-%d", g, i), "s", "f", nil, "b", 1, false, nil)
						release()
						if err != nil {
							errs <- err
							return
						}
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Fatal(err)
			}
			if got := sm.PeakOpen(); got > limit {
				t.Errorf("PeakOpen = %d, want <= %d", got, limit)
			}
			if got := sm.OpenCount(); got > limit {
				t.Errorf("OpenCount = %d, want <= %d", got, limit)
			}
			sm.mu.Lock()
			defer sm.mu.Unlock()
			for e := sm.lruList.Front(); e != nil; e = e.Next() {
				if r := e.Value.(*searchEntry).refs; r != 0 {
					t.Errorf("search entry leaked %d pins", r)
				}
			}
		})
	}
}

func assertNoPins(t *testing.T, m *MetadataManager) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for e := m.lruList.Front(); e != nil; e = e.Next() {
		if r := e.Value.(*lruEntry).refs; r != 0 {
			t.Errorf("entry %s leaked %d pins", e.Value.(*lruEntry).userID, r)
		}
	}
}

// TestBorrowKeepsHotSet pins that a background walk over many accounts does
// not flush the entries foreground callers keep warm.
func TestBorrowKeepsHotSet(t *testing.T) {
	const limit = 4
	m := newTestManager(t, WithMaxOpen(limit))
	for i := range limit {
		if _, err := m.OpenUser(userN(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 100; i < 150; i++ {
		_, release, err := m.Borrow(userN(i))
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	m.mu.Lock()
	hot := 0
	for i := range limit {
		if _, ok := m.cache[userN(i)]; ok {
			hot++
		}
	}
	cold := 0
	for e := m.lruList.Front(); e != nil; e = e.Next() {
		if e.Value.(*lruEntry).cold {
			cold++
		}
	}
	m.mu.Unlock()
	if hot < limit-1 {
		t.Errorf("hot users still cached = %d, want >= %d", hot, limit-1)
	}
	if cold != 0 {
		t.Errorf("%d cold databases left open", cold)
	}
	if got := m.PeakOpen(); got > limit {
		t.Errorf("PeakOpen = %d, want <= %d", got, limit)
	}
}

// TestBorrowedEntryUsedByForegroundStays pins that a foreground hit on a
// borrowed entry keeps it after the borrower releases.
func TestBorrowedEntryUsedByForegroundStays(t *testing.T) {
	m := newTestManager(t, WithMaxOpen(4))
	_, release, err := m.Borrow("u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.QueryByTag("u1", "x"); err != nil {
		t.Fatal(err)
	}
	release()
	if got := m.OpenCount(); got != 1 {
		t.Fatalf("OpenCount = %d, want 1", got)
	}
}

func TestBorrowRejectsInvalidUserID(t *testing.T) {
	m := newTestManager(t)
	for _, id := range []string{"", "../x", "a/b", ".."} {
		if _, _, err := m.Borrow(id); err == nil {
			t.Errorf("Borrow(%q) succeeded", id)
		}
	}
	sm := newTestSearchManager(t)
	for _, id := range []string{"", "../x", "a/b"} {
		if _, _, err := sm.BorrowMail(id); err == nil {
			t.Errorf("BorrowMail(%q) succeeded", id)
		}
	}
}

func TestDeleteUserWaitsForPin(t *testing.T) {
	m := newTestManager(t, WithMaxOpen(2))
	idx, release, err := m.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.DeleteUser("u1") }()
	select {
	case err := <-done:
		t.Fatalf("DeleteUser returned while pinned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := idx.QueryByTag("x"); err != nil {
		t.Fatalf("pinned index closed by DeleteUser: %v", err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DeleteUser did not finish after release")
	}
	if got := m.OpenCount(); got != 0 {
		t.Fatalf("OpenCount = %d, want 0", got)
	}
}

func TestSearchDeleteUserWaitsForPin(t *testing.T) {
	sm := newTestSearchManager(t)
	_, release, err := sm.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sm.DeleteUser("u1") }()
	select {
	case err := <-done:
		t.Fatalf("DeleteUser returned while pinned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DeleteUser did not finish after release")
	}
}

// TestCloseDoesNotWaitForPins pins that shutdown never hangs on a leaked pin,
// and that releasing afterwards is harmless.
func TestCloseDoesNotWaitForPins(t *testing.T) {
	m, err := NewMetadataManager(t.TempDir(), WithMaxOpen(2))
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := m.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close hung on a pinned entry")
	}
	release()
	release() // idempotent
	if got := m.OpenCount(); got != 0 {
		t.Fatalf("OpenCount = %d, want 0", got)
	}

	sm, err := NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, srelease, err := sm.acquire("u1", false)
	if err != nil {
		t.Fatal(err)
	}
	go func() { done <- sm.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("search Close hung on a pinned entry")
	}
	srelease()
}

func TestUserIndexCloseIdempotent(t *testing.T) {
	m := newTestManager(t)
	idx, err := m.OpenUser("u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestWithMaxOpenIndexesIgnoresNonPositive(t *testing.T) {
	for _, n := range []int{-1, 0} {
		sm, err := NewSearchManager(t.TempDir(), WithMaxOpenIndexes(n))
		if err != nil {
			t.Fatal(err)
		}
		if sm.maxOpen != DefaultMaxOpenSearchIndexes {
			t.Errorf("WithMaxOpenIndexes(%d): maxOpen = %d", n, sm.maxOpen)
		}
		_ = sm.Close()
	}
	sm, err := NewSearchManager(t.TempDir(), WithMaxOpenIndexes(7))
	if err != nil {
		t.Fatal(err)
	}
	defer sm.Close()
	if sm.maxOpen != 7 {
		t.Errorf("maxOpen = %d, want 7", sm.maxOpen)
	}
}
