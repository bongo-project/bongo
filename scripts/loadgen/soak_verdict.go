package main

import (
	"fmt"
	"sort"
)

// The soak's components, in report order. They are the component labels of
// the server's bongo_disk_bytes.
var soakComponents = []string{"pebble", "blobs", "sqlite", "search", "raft_log", "raft_snapshots", "spool"}

// Verdict limits. All are ratios: a wall-clock or absolute bound would hold on
// one machine and fail on another.
const (
	// soakMaxFinalRatio is how far the final size may stand above the size
	// after the first round.
	soakMaxFinalRatio = 1.10
	// soakMaxLastGrowth is how far the final size may stand above the one
	// before it. A component still climbing at the end is not at steady state
	// even if the climb is small.
	soakMaxLastGrowth = 1.05
	// soakLevelBand is how far apart the largest and smallest of the last
	// three rounds may be for a component to count as levelled.
	soakLevelBand = 1.10
	// soakFloorBytes is the size below which a component is too small for a
	// ratio to mean anything (a few filesystem blocks).
	soakFloorBytes = 64 << 10
)

// soakSample is one round's figures, per component, in bytes.
type soakSample struct {
	Round      int                `json:"round"`
	Components map[string]float64 `json:"components"`
	// External is the same figures from a walk of the data directory, for the
	// cross-check. Components the walk cannot tell apart are absent.
	External map[string]float64 `json:"external,omitempty"`
	// RaftLogEntries is the number of Raft log entries on the node.
	RaftLogEntries float64 `json:"raft_log_entries"`
	// SnapshotsOnDisk is the number of finished Raft snapshots in the data directory.
	SnapshotsOnDisk int `json:"snapshots_on_disk"`
}

// soakVerdict is the outcome for one component.
type soakVerdict struct {
	Component string  `json:"component"`
	First     float64 `json:"after_round_1_bytes"`
	Final     float64 `json:"final_bytes"`
	Peak      float64 `json:"peak_bytes"`
	// FinalRatio is final over after-round-1; LastGrowth is final over the
	// round before it. Both are 0 when the component is below the floor.
	FinalRatio float64 `json:"final_over_round_1"`
	LastGrowth float64 `json:"final_over_previous"`
	Bounded    bool    `json:"bounded"`
	// Levelled says the last three rounds lie within soakLevelBand of each
	// other. A component that fills to a flush or a compaction and then falls
	// back is levelled and can still fail the round-1 test when round 1 was
	// taken while it was filling; the report shows both so the reader can tell.
	Levelled bool   `json:"levelled_last_3_rounds"`
	Reason   string `json:"reason,omitempty"`
}

// soakVerdicts judges every component that appears in the samples. It needs
// at least three rounds: a round-1 figure, a previous one and a final one.
func soakVerdicts(samples []soakSample) ([]soakVerdict, error) {
	if len(samples) < 3 {
		return nil, fmt.Errorf("a verdict needs at least 3 rounds, got %d", len(samples))
	}
	seen := map[string]bool{}
	for _, s := range samples {
		for c := range s.Components {
			seen[c] = true
		}
	}
	var names []string
	for _, c := range soakComponents {
		if seen[c] {
			names = append(names, c)
			delete(seen, c)
		}
	}
	rest := make([]string, 0, len(seen))
	for c := range seen {
		rest = append(rest, c)
	}
	sort.Strings(rest)
	names = append(names, rest...)

	out := make([]soakVerdict, 0, len(names))
	for _, c := range names {
		v := soakVerdict{Component: c}
		first, okFirst := samples[0].Components[c]
		prev, okPrev := samples[len(samples)-2].Components[c]
		final, okFinal := samples[len(samples)-1].Components[c]
		for _, s := range samples {
			v.Peak = max(v.Peak, s.Components[c])
		}
		v.First, v.Final = first, final
		v.Levelled = levelled(samples[len(samples)-3:], c)
		switch {
		case !okFirst || !okPrev || !okFinal:
			v.Reason = "not reported in every round"
		case max(first, prev, final) < soakFloorBytes:
			v.Bounded = true
			v.Reason = "below the size at which a ratio means anything"
		default:
			v.FinalRatio = soakRatio(final, first)
			v.LastGrowth = soakRatio(final, prev)
			switch {
			case v.FinalRatio > soakMaxFinalRatio:
				v.Reason = fmt.Sprintf("final size is %.2fx the size after round 1 (limit %.2fx)", v.FinalRatio, soakMaxFinalRatio)
			case v.LastGrowth > soakMaxLastGrowth:
				v.Reason = fmt.Sprintf("still growing: final size is %.2fx the round before (limit %.2fx)", v.LastGrowth, soakMaxLastGrowth)
			default:
				v.Bounded = true
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// levelled reports whether the component is present in every given round and
// its largest figure is within soakLevelBand of its smallest. Figures below the
// floor count as levelled.
func levelled(rounds []soakSample, c string) bool {
	lo, hi := -1.0, 0.0
	for _, s := range rounds {
		v, ok := s.Components[c]
		if !ok {
			return false
		}
		if lo < 0 || v < lo {
			lo = v
		}
		hi = max(hi, v)
	}
	if hi < soakFloorBytes {
		return true
	}
	return lo > 0 && hi/lo <= soakLevelBand
}

func soakRatio(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return a / b
}

// soakRound is what one round does. Accounts index the seeded accounts.
type soakRound struct {
	Round int
	// Accounts are the accounts the round touches: all of them in round 1, then
	// half, rotating, so every account is worked on in some rounds and left
	// alone in others.
	Accounts []int
	// MoveEvery moves every MoveEvery-th message of INBOX (2 is half) to the
	// archive folder.
	MoveEvery int
	// ExpungeEvery marks every ExpungeEvery-th message of INBOX deleted and
	// expunges it.
	ExpungeEvery int
	// RefillINBOX appends fresh messages until INBOX holds its original count
	// again, so each round removes and re-adds the same amount of mail.
	RefillINBOX bool
	// EmptyArchive removes every message of the archive folder, then
	// RefillArchive appends this many fresh ones.
	EmptyArchive  bool
	RefillArchive int
}

// planSoakRounds is the plan: rounds rounds over accounts accounts. Round 1
// works on every account, so the mail the seed wrote is replaced by the soak's
// own and round 1 is a fair baseline; every later round works on half of the
// accounts, starting one account further on. perAccount is the seeded INBOX
// size.
func planSoakRounds(accounts, rounds, perAccount int) ([]soakRound, error) {
	switch {
	case accounts < 2:
		return nil, fmt.Errorf("need at least 2 accounts, got %d", accounts)
	case rounds < 3:
		return nil, fmt.Errorf("need at least 3 rounds for a verdict, got %d", rounds)
	case perAccount < 4:
		return nil, fmt.Errorf("need at least 4 messages per account, got %d", perAccount)
	}
	half := (accounts + 1) / 2
	plan := make([]soakRound, 0, rounds)
	for r := 1; r <= rounds; r++ {
		idx := make([]int, 0, accounts)
		if r == 1 {
			for i := range accounts {
				idx = append(idx, i)
			}
		} else {
			for i := range half {
				idx = append(idx, ((r-2)*half/2+i)%accounts)
			}
			sort.Ints(idx)
		}
		plan = append(plan, soakRound{
			Round: r, Accounts: idx,
			MoveEvery: 2, ExpungeEvery: 4, RefillINBOX: true,
			EmptyArchive: true, RefillArchive: perAccount / 2,
		})
	}
	return plan, nil
}
