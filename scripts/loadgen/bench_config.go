package main

import (
	"flag"
	"fmt"
	"time"
)

// benchOptions are the bench subcommand's flags. The plan flags (users,
// messages per user, seed and the mixes) are the seed subcommand's, in
// Config.Seed.
type benchOptions struct {
	Bin          string
	Dir          string
	Out          string
	Label        string
	Commit       string
	Runs         int
	Duration     time.Duration
	Rate         float64
	Workers      int
	MessageSize  int
	IMAPActive   int
	DAV          int
	FetchCount   int
	Threshold    float64
	Settle       time.Duration
	ReadyTimeout time.Duration
	DrainTimeout time.Duration
	Keep         bool
	// CostMessages and CostRecipients shape the delivery cost pass: how many
	// messages each of its two passes sends, and how many distinct recipients
	// each message of the second pass has.
	CostMessages   int
	CostRecipients int
	// CompressBlobs is "", "on" or "off": whether the server under test is
	// configured with storage.compress_blobs. Empty leaves the key out, so a
	// release without it can still be measured.
	CompressBlobs string
	// FetchProtocols adds POP3 RETR and web message download to the fetch pass.
	FetchProtocols bool
	// Rule is which figures the agreement check gates (--gate-min-samples,
	// --gate-min-latency-ms).
	Rule gateRule
}

func init() {
	subcommandFlags["bench"] = addBenchFlags
}

// benchDefaultUsers and benchDefaultMessages are the fixed quick plan: 500
// messages in the default size mix, enough to give every component a shape
// and small enough to seed in about a minute.
const (
	benchDefaultUsers    = 20
	benchDefaultMessages = 25
)

func addBenchFlags(fs *flag.FlagSet, cfg *Config) {
	o := &cfg.Bench
	addPlanFlags(fs, &cfg.Seed)
	// The benchmark's own plan is smaller than the seed subcommand's.
	cfg.Seed.Users, cfg.Seed.MessagesPerUser = benchDefaultUsers, benchDefaultMessages
	fs.Lookup("users").DefValue = fmt.Sprint(benchDefaultUsers)
	fs.Lookup("messages-per-user").DefValue = fmt.Sprint(benchDefaultMessages)

	fs.StringVar(&o.Bin, "bench-bongo-bin", "", "bench: the bongo binary to measure (required); it is run as a child process and never linked")
	fs.StringVar(&o.Dir, "bench-dir", "", "bench: scratch directory for the data, certificate, secret and logs (required; must be empty or absent and outside any git repository)")
	fs.StringVar(&o.Out, "bench-out", "bench-report.json", "bench: report JSON to write; a .md summary is written beside it")
	fs.StringVar(&o.Label, "bench-label", "", "bench: version label recorded in the report, for example v0.17.0 (required)")
	fs.StringVar(&o.Commit, "bench-commit", "", "bench: commit of the build, recorded as given")
	fs.IntVar(&o.Runs, "bench-runs", 2, "bench: runs from identical seeded data; the figures are their median (the mean of two)")
	fs.DurationVar(&o.Duration, "bench-duration", 10*time.Second, "bench: how long SMTP sends in each run")
	fs.Float64Var(&o.Rate, "bench-rate", 100, "bench: messages a second the SMTP generator offers; set above what the server delivers, so the run measures the server")
	fs.IntVar(&o.Workers, "bench-smtp-workers", 32, "bench: SMTP connections")
	fs.IntVar(&o.MessageSize, "bench-message-size", 2048, "bench: body size in bytes of the SMTP load and the probe")
	fs.IntVar(&o.IMAPActive, "bench-imap-active", 10, "bench: IMAP clients that log in and fetch on a cycle during the load")
	fs.IntVar(&o.DAV, "bench-dav", 5, "bench: CalDAV and CardDAV clients during the load")
	fs.IntVar(&o.FetchCount, "bench-fetch-count", 200, "bench: UID FETCH repeats per message size in each of the 5 blocks of the fetch pass (each figure is the median of the blocks')")
	fs.Float64Var(&o.Threshold, "bench-threshold", 10, "bench: percent within which two runs agree on a figure")
	addGateFlags(fs, &o.Rule, "bench")
	fs.DurationVar(&o.Settle, "bench-settle", 5*time.Second, "bench: idle wait after a server is ready, before the load and before the idle reading")
	fs.DurationVar(&o.ReadyTimeout, "bench-ready-timeout", 15*time.Minute, "bench: how long a server may take to become ready (the rebuild start re-indexes all mail and takes minutes)")
	fs.DurationVar(&o.DrainTimeout, "bench-drain-timeout", 10*time.Minute, "bench: how long the server may take to deliver and index what it accepted")
	fs.IntVar(&o.CostMessages, "bench-cost-messages", 20, "bench: messages each pass of the delivery cost pass sends, one at a time on a quiet server (0 skips the pass)")
	fs.IntVar(&o.CostRecipients, "bench-cost-recipients", 4, "bench: distinct recipients on each message of the second cost pass (the first pass has one); at most --users minus 2")
	fs.StringVar(&o.CompressBlobs, "bench-compress-blobs", "", "bench: \"on\" or \"off\" writes storage.compress_blobs into the server configuration (the seed and the load then store blobs that way); empty leaves the key out, as a release before it needs")
	fs.BoolVar(&o.FetchProtocols, "bench-fetch-protocols", false, "bench: also time POP3 RETR and the web message download of the small and large message (figures fetch.pop3_* and fetch.web_*); turns the POP3 listeners on")
	fs.BoolVar(&o.Keep, "bench-keep", false, "bench: keep the scratch directory afterwards (it holds the seeded mail and the generated certificate)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), benchHelp)
		fs.PrintDefaults()
	}
}

const benchHelp = `usage: loadgen bench --target-allow 127.0.0.1 --test-domain bongo.test --bench-bongo-bin BIN --bench-dir DIR --bench-label VERSION [flags]

Runs a fixed short benchmark against a bongo binary on this machine and writes
a report (JSON, and a Markdown summary beside it) that any change can be
checked against with "report-compare --report-compare-gate regression".

The binary is run as a child process, exactly as an operator would, with a
generated single-node configuration (loopback, a self-signed certificate for
bongo.test, a 0600 secret) in the scratch directory. Nothing of the server is
linked into loadgen, so the same command measures v0.17.0 and a new build.
Because the configuration uses only keys every release since v0.17.0 knows,
the two can be compared.

Order of work:
  1. Seed once: users and messages by the plan flags (default 20 x 25 in the
     default size mix), plus one small (4 KiB) and one large (1 MiB) message at
     known UIDs for the fetch pass. Stop the server cleanly and keep the bytes.
  2. For each of --bench-runs runs, from a fresh copy of those bytes:
     start (timed to ready), settle, then SMTP at --bench-rate for
     --bench-duration with IMAP, DAV, the delivery probe and /metrics sampling
     beside it; wait for the server to deliver and index everything it
     accepted; settle, then fetch the small and the large message in 5 blocks of
     --bench-fetch-count (each figure the median of the blocks');
     stop cleanly and walk the data directory; start again with the
     derived-index marker removed (the rebuild start) and read idle memory and
     open files.

Figures and how each is computed (docs/performance.md has the long form):
  delivered messages a second   accepted messages / time from the first send
                                until the spool, the queue and the search
                                backlog were all empty
  search lag, IMAP and DAV      the delivery probe, and the clients' latencies
                                (DAV login is each client's first request)
  fetch small and large         exact p50 and p99 of repeated UID FETCH
  startup                       exec to /metrics and the IMAP greeting both up
  memory and open files         from /metrics during the load, and idle after
                                the rebuild start
  Raft writes, FSM applies and  growth of bongo_raft_apply_seconds_count,
  WAL fsyncs per message        bongo_raft_fsm_apply_seconds_count and
                                bongo_pebble_wal_fsync_seconds_count over the
                                same window / accepted messages; not measured
                                when a counter went backwards
  Raft writes, FSM applies,     a quiet pass after the rebuild start: --bench-cost-messages
  WAL fsyncs and index commits  messages sent one at a time with one recipient, then
  per delivered message         again with --bench-cost-recipients distinct recipients,
  (raft_cost.single and .multi) the same counters read before and after each pass plus
                                bongo_index_sqlite_commits_total and
                                bongo_index_bleve_batches_total; sequential on
                                purpose, because concurrent load merges WAL fsyncs.
                                Index figures are UserIndex.IndexMail commits (header
                                and preview writes not counted) and Bleve Index
                                calls, not measured fsyncs
  disk                          a walk of the data directory after the clean
                                stop, by component, per message and against
                                the raw seeded bytes

The report's figures are the median of the runs. Every figure that is gated by
report-compare is then checked between the runs: any pair differing by more
than --bench-threshold percent is listed under "agreement", and the summary
says "runs do not agree on: ..." with exit 5. A figure is gated only when it
rests on at least --gate-min-samples samples (default 100) in both runs and,
for a latency, when the runs are at least --gate-min-latency-ms apart (default
0.1 ms); every figure carries its count. The others (the client operations and
the probe with a handful of samples, sub-millisecond differences, and the
start times and idle readings, which are one reading per run) are listed under
agreement.informational with the reason and never set exit 5;
--gate-min-samples 1 gates the single-reading figures as well. Nothing is
tuned to make runs agree. Other work on the machine, and an index that is
still catching up, make them disagree; run it when the machine is quiet.

Exit 0 ok, 1 failed, 2 refused, 3 a run was invalid (the generator saturated),
5 the runs do not agree on every gated figure.

`
