package main

import (
	"flag"
	"fmt"
	"strings"
	"time"
)

// soakOptions are the soak subcommand's flags. The plan flags (users,
// messages per user, seed and the mixes) are the seed subcommand's, in
// Config.Seed, with the benchmark's quick defaults.
type soakOptions struct {
	Bin           string
	Dir           string
	Out           string
	Label         string
	Commit        string
	Rounds        int
	GCInterval    time.Duration
	GCMinAge      time.Duration
	GCTicks       int
	DiskInterval  time.Duration
	RaftThreshold int
	RaftTrailing  int
	RaftInterval  time.Duration
	SearchOpen    int
	Settle        time.Duration
	ReadyTimeout  time.Duration
	DrainTimeout  time.Duration
	Keep          bool
}

func init() {
	subcommandFlags["soak"] = addSoakFlags
}

func addSoakFlags(fs *flag.FlagSet, cfg *Config) {
	o := &cfg.Soak
	addPlanFlags(fs, &cfg.Seed)
	cfg.Seed.Users, cfg.Seed.MessagesPerUser = benchDefaultUsers, benchDefaultMessages
	fs.Lookup("users").DefValue = fmt.Sprint(benchDefaultUsers)
	fs.Lookup("messages-per-user").DefValue = fmt.Sprint(benchDefaultMessages)

	fs.StringVar(&o.Bin, "soak-bongo-bin", "", "soak: the bongo binary, built with -tags soakhooks (required); it is run as a child process")
	fs.StringVar(&o.Dir, "soak-dir", "", "soak: scratch directory (required; must be empty or absent and outside any git repository)")
	fs.StringVar(&o.Out, "soak-out", "soak-report.json", "soak: report JSON to write; a .md summary is written beside it")
	fs.StringVar(&o.Label, "soak-label", "", "soak: version label recorded in the report (required)")
	fs.StringVar(&o.Commit, "soak-commit", "", "soak: commit of the build, recorded as given")
	fs.IntVar(&o.Rounds, "soak-rounds", 5, "soak: rounds of moves, expunges and an emptied and refilled folder (at least 3)")
	fs.DurationVar(&o.GCInterval, "soak-gc-interval", 30*time.Second, "soak: blob garbage collection interval the server is started with (BONGO_SOAK_GC_INTERVAL)")
	fs.DurationVar(&o.GCMinAge, "soak-gc-min-age", time.Minute, "soak: minimum age before a message or blob is reclaimed (BONGO_SOAK_GC_MIN_AGE)")
	fs.IntVar(&o.GCTicks, "soak-gc-ticks", 3, "soak: garbage collection ticks to wait after each round, at least 3 (expunge, then metadata, then blob)")
	fs.DurationVar(&o.DiskInterval, "soak-disk-interval", 5*time.Second, "soak: how often the server samples disk use (BONGO_SOAK_DISK_INTERVAL)")
	fs.IntVar(&o.RaftThreshold, "soak-raft-threshold", 1024, "soak: cluster.raft.snapshot_threshold; 0 keeps the server default")
	fs.IntVar(&o.RaftTrailing, "soak-raft-trailing", 512, "soak: cluster.raft.trailing_logs; 0 keeps the server default")
	fs.DurationVar(&o.RaftInterval, "soak-raft-interval", 10*time.Second, "soak: cluster.raft.snapshot_interval, how often the threshold is checked")
	fs.IntVar(&o.SearchOpen, "soak-max-open-indexes", 0, "soak: storage.max_open_search_indexes; 0 keeps the server default. A small value makes accounts leave the open-index cache, to see what an index that is not open does to disk")
	fs.DurationVar(&o.Settle, "soak-settle", 5*time.Second, "soak: idle wait after the server is ready")
	fs.DurationVar(&o.ReadyTimeout, "soak-ready-timeout", 15*time.Minute, "soak: how long the server may take to become ready")
	fs.DurationVar(&o.DrainTimeout, "soak-drain-timeout", 10*time.Minute, "soak: how long the server may take to deliver and index what it accepted")
	fs.BoolVar(&o.Keep, "soak-keep", false, "soak: keep the scratch directory afterwards")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), soakHelp)
		fs.PrintDefaults()
	}
}

const soakHelp = `usage: loadgen soak --target-allow 127.0.0.1 --test-domain bongo.test --soak-bongo-bin BIN --soak-dir DIR --soak-label VERSION [flags]

Checks that disk use returns towards a steady state when mail is deleted,
moved and expunged (docs/storage.md, "Storage stays bounded").

BIN must be built with the soakhooks tag (make soak does this), which lets the
blob garbage collector run on a short interval and minimum age and the server
sample disk use every few seconds. Nothing else about the server changes, and
a release binary does not have the hooks.

Order of work:
  1. Seed the benchmark's quick plan (20 accounts x 25 messages) and stop the
     server cleanly.
  2. Start a copy of that data with blob_gc on and a small Raft retention.
  3. Each of --soak-rounds rounds, over IMAP, in half of the accounts: move
     every second INBOX message to Archive, mark every fourth INBOX message
     deleted and expunge it, empty Archive, then append fresh mail to INBOX
     and Archive until each holds what it held before. Wait for the server to
     deliver and index, wait --soak-gc-ticks garbage collection ticks, wait
     for a disk sample taken after that, then record bongo_disk_bytes and a
     walk of the data directory.
  4. Stop the server cleanly and write the report.

A component is bounded when its final size is at most 1.10 times its size
after round 1 and at most 1.05 times its size one round earlier. Only ratios
are used. Exit 0 when every component is bounded, 5 when one is not, 1 failed,
2 refused.

`

// soakExtraConfig applies the soak's settings to the benchmark's generated
// configuration: blob_gc on, and a small Raft retention unless the options ask
// for the defaults.
func soakExtraConfig(base string, o soakOptions) (string, error) {
	const (
		storageOld = "  pebble {\n  }\n}\n"
		raftOld    = "  raft {\n    port = "
	)
	if !strings.Contains(base, storageOld) || !strings.Contains(base, raftOld) {
		return "", fmt.Errorf("the benchmark configuration changed shape; update soakExtraConfig")
	}
	storageNew := "  pebble {\n  }\n  blob_gc = \"on\"\n"
	if o.SearchOpen > 0 {
		storageNew += fmt.Sprintf("  max_open_search_indexes = %d\n", o.SearchOpen)
	}
	out := strings.Replace(base, storageOld, storageNew+"}\n", 1)
	if o.RaftThreshold > 0 || o.RaftTrailing > 0 {
		var extra strings.Builder
		if o.RaftThreshold > 0 {
			fmt.Fprintf(&extra, "    snapshot_threshold = %d\n", o.RaftThreshold)
		}
		if o.RaftTrailing > 0 {
			fmt.Fprintf(&extra, "    trailing_logs = %d\n", o.RaftTrailing)
		}
		fmt.Fprintf(&extra, "    snapshot_interval = %q\n", o.RaftInterval.String())
		out = strings.Replace(out, raftOld, "  raft {\n"+extra.String()+"    port = ", 1)
	}
	return out, nil
}
