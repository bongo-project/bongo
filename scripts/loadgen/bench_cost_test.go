package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func costRec(raft, fsm, fsync, sqlite, bleve float64) sampleRecord {
	return sampleRecord{
		RaftApplyCount: fp(raft), FSMApplyCount: fp(fsm), Fsync: &fsyncSample{Count: uint64(fsync)},
		SQLiteCommits: fp(sqlite), BleveBatches: fp(bleve),
	}
}

func TestCostFiguresOf(t *testing.T) {
	tests := []struct {
		name       string
		s0, s1     sampleRecord
		accepted   int64
		recipients int
		check      func(t *testing.T, c *costFigures)
		wantWhy    []string // keys that must carry a reason
	}{
		{
			name: "one recipient", s0: costRec(10, 10, 30, 5, 5), s1: costRec(30, 30, 90, 25, 25),
			accepted: 20, recipients: 1,
			check: func(t *testing.T, c *costFigures) {
				eq(t, "writes", c.WritesPerMessage, 1)
				eq(t, "fsm", c.FSMAppliesPerMessage, 1)
				eq(t, "wal fsyncs", c.WALFsyncsPerMessage, 3)
				eq(t, "sqlite", c.SQLiteCommitsPerMsg, 1)
				eq(t, "bleve", c.BleveBatchesPerMessage, 1)
				eq(t, "writes per recipient", c.WritesPerRecipient, 1)
			},
		},
		{
			name: "four recipients", s0: costRec(0, 0, 0, 0, 0), s1: costRec(80, 80, 240, 80, 80),
			accepted: 20, recipients: 4,
			check: func(t *testing.T, c *costFigures) {
				eq(t, "writes", c.WritesPerMessage, 4)
				eq(t, "wal fsyncs", c.WALFsyncsPerMessage, 12)
				eq(t, "writes per recipient", c.WritesPerRecipient, 1)
				eq(t, "fsyncs per recipient", c.WALFsyncsPerRecipient, 3)
			},
		},
		{
			name: "a counter that went backwards is nil with a reason", s0: costRec(100, 10, 30, 5, 5), s1: costRec(20, 30, 90, 25, 25),
			accepted: 20, recipients: 1,
			check: func(t *testing.T, c *costFigures) {
				if c.WritesPerMessage != nil || c.WritesPerRecipient != nil {
					t.Errorf("backwards counter gave %v", c.WritesPerMessage)
				}
				eq(t, "fsm", c.FSMAppliesPerMessage, 1)
			},
			wantWhy: []string{"p.writes_per_message"},
		},
		{
			name: "no accepted message is nil everywhere", s0: costRec(0, 0, 0, 0, 0), s1: costRec(5, 5, 15, 5, 5),
			accepted: 0, recipients: 1,
			check: func(t *testing.T, c *costFigures) {
				for _, v := range []*float64{c.WritesPerMessage, c.FSMAppliesPerMessage, c.WALFsyncsPerMessage, c.SQLiteCommitsPerMsg, c.BleveBatchesPerMessage, c.WritesPerRecipient} {
					if v != nil {
						t.Errorf("figure %v with no accepted message", *v)
					}
				}
			},
			wantWhy: []string{"p.writes_per_message", "p.wal_fsyncs_per_message", "p.sqlite_commits_per_message"},
		},
		{
			name: "series the server does not expose", s0: sampleRecord{RaftApplyCount: fp(1)}, s1: sampleRecord{RaftApplyCount: fp(3)},
			accepted: 2, recipients: 1,
			check: func(t *testing.T, c *costFigures) {
				eq(t, "writes", c.WritesPerMessage, 1)
				if c.WALFsyncsPerMessage != nil || c.SQLiteCommitsPerMsg != nil {
					t.Error("an unexposed series gave a figure")
				}
			},
			wantWhy: []string{"p.wal_fsyncs_per_message", "p.sqlite_commits_per_message", "p.bleve_batches_per_message"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			why := map[string]string{}
			c := costFiguresOf("p", tc.s0, tc.s1, tc.accepted, tc.recipients, why)
			if c.Messages != tc.accepted || c.Recipients != tc.recipients {
				t.Errorf("messages %d recipients %d", c.Messages, c.Recipients)
			}
			tc.check(t, c)
			for _, k := range tc.wantWhy {
				if why[k] == "" {
					t.Errorf("no reason for %s; reasons: %v", k, why)
				}
			}
			if len(tc.wantWhy) == 0 && len(why) != 0 {
				t.Errorf("unexpected reasons: %v", why)
			}
		})
	}
}

func eq(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// Every key of the cost figures is a name the gate knows, lower is better for
// the figures and the counts are bookkeeping.
func TestCostFiguresAreGated(t *testing.T) {
	c := costFiguresOf("p", costRec(0, 0, 0, 0, 0), costRec(4, 4, 12, 4, 4), 4, 2, map[string]string{})
	raw, err := json.Marshal(&benchExtras{RaftCost: &raftCostFigures{Single: c, Multi: c}})
	if err != nil {
		t.Fatal(err)
	}
	flat, err := flattenMetrics(raw)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for k := range flat {
		if !strings.HasPrefix(k, "raft_cost.") {
			continue
		}
		kind, known := classifyMetric(k)
		if !known {
			t.Errorf("%s is not classified", k)
		}
		if strings.HasSuffix(k, "_per_message") || strings.HasSuffix(k, "_per_recipient") {
			n++
			if kind != kindMeasured || directionOf(k) != dirLower {
				t.Errorf("%s is not a gated lower-is-better figure", k)
			}
		}
	}
	if n != 14 {
		t.Errorf("%d gated cost figures, want 14", n)
	}
}

func TestParseScrapeIndexCommits(t *testing.T) {
	var rec sampleRecord
	body := "# TYPE bongo_index_sqlite_commits_total counter\nbongo_index_sqlite_commits_total 7\n" +
		"# TYPE bongo_index_bleve_batches_total counter\nbongo_index_bleve_batches_total 9\n"
	if err := parseScrape([]byte(body), &rec); err != nil {
		t.Fatal(err)
	}
	eq(t, "sqlite", rec.SQLiteCommits, 7)
	eq(t, "bleve", rec.BleveBatches, 9)
	var none sampleRecord
	if err := parseScrape([]byte("# TYPE process_open_fds gauge\nprocess_open_fds 5\n"), &none); err != nil {
		t.Fatal(err)
	}
	if none.SQLiteCommits != nil || none.BleveBatches != nil {
		t.Error("absent series must be nil")
	}
}

func TestBenchMarkdownCostRows(t *testing.T) {
	doc := &benchDoc{
		Meta:    benchMeta{Label: "v0", Runs: 1, Sources: map[string]string{}},
		Valid:   true,
		Figures: nestFlat(map[string]float64{"raft_cost.single.writes_per_message": 1, "raft_cost.multi.writes_per_message": 4, "raft_cost.multi.recipients": 4}),
	}
	var b strings.Builder
	doc.writeMarkdown(&b)
	for _, want := range []string{"Quiet pass, 1 recipient: Raft writes per message | 1 |", "Quiet pass, several recipients: Raft writes per message | 4 |", "recipients per message | 4 |", "header and preview writes of the same delivery are further SQLite commits, not counted"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, b.String())
		}
	}
}
