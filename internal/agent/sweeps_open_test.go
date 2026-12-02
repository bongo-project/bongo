package agent

import (
	"fmt"
	"testing"
	"time"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/store"
)

// TestSweepsOpenNoUserDatabases pins that the leader's per-account sweeps read
// Pebble and system.db only: they must not open (or evict) per-user SQLite
// databases or search indexes, however many accounts exist.
func TestSweepsOpenNoUserDatabases(t *testing.T) {
	a := blobGCLeaderTestAgent(t)
	var orphan string
	for i := range 6 {
		uid, err := auth.CreateUser(a, a.Metadata, fmt.Sprintf("sweep%d@localhost", i), "Sweep", "pass1234", false)
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		orphan = uid
	}
	// Let the FSM's asynchronous indexing for the new accounts finish before
	// taking the baseline, so only the sweeps can move the counters.
	if !a.Raft.FSM.WaitIdle(20 * time.Second) {
		t.Fatal("FSM indexer did not drain")
	}
	metaBefore, searchBefore := waitOpenedStable(t, a)

	// One orphaned user row (profile removed behind the FSM's back, as older
	// nodes left it), so the sweep's delete branch runs too.
	if err := a.Store.Delete([]byte("/user/" + orphan + "/profile")); err != nil {
		t.Fatalf("delete profile: %v", err)
	}

	prev := a.sweepOrphanedUsers(map[string]bool{})
	if !prev[orphan] {
		t.Fatal("orphan not marked on the first pass")
	}
	a.sweepOrphanedUsers(prev)
	var one int
	if err := a.Metadata.System.DB().QueryRow("SELECT 1 FROM users WHERE id = ?", orphan).Scan(&one); err == nil {
		t.Fatal("orphaned user row not deleted on the second pass")
	}
	prevMail := a.sweepOrphanedMail(map[string]bool{}, 0)
	a.sweepOrphanedMail(prevMail, 0)
	a.sweepGhostUserTrees(map[string]bool{})
	now := time.Now()
	a.sweepSendLogs(now, store.SendLogTTL)
	a.sweepVacationSent(now, store.VacationSentTTL)
	a.sweepReminderSent(now, store.ReminderSentTTL)
	a.sweepDeviceLinks(now, store.AppPasswordTicketSweepGrace)
	a.sweepOrphanedGrants(map[string]bool{})
	a.recomputeDomainUsage()

	if got := a.Metadata.OpenedTotal() - metaBefore; got != 0 {
		t.Errorf("sweeps opened %d user databases, want 0", got)
	}
	if got := a.Search.OpenedTotal() - searchBefore; got != 0 {
		t.Errorf("sweeps opened %d search indexes, want 0", got)
	}
}

// waitOpenedStable returns the opened-total counters once they have read the
// same for several consecutive polls, so late asynchronous work cannot land in
// the measured window. The deadline is generous; only stability is asserted.
func waitOpenedStable(t *testing.T, a *Agent) (meta, search int) {
	t.Helper()
	const want = 5
	meta, search = a.Metadata.OpenedTotal(), a.Search.OpenedTotal()
	same := 0
	deadline := time.Now().Add(20 * time.Second)
	for same < want {
		if time.Now().After(deadline) {
			t.Fatal("opened-total counters did not settle")
		}
		time.Sleep(20 * time.Millisecond)
		m, s := a.Metadata.OpenedTotal(), a.Search.OpenedTotal()
		if m == meta && s == search {
			same++
			continue
		}
		meta, search, same = m, s, 0
	}
	return meta, search
}
