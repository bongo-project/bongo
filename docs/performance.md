# Performance: startup and open files

This page records what the server holds open at startup and during background
work, how that was measured, and how to size the open-file limit. It is the
report the v0.19 criteria call the "US-P1 report" for the startup and open-file
part; when US-P1 lands with its own report, this page stays the reference for
those figures and the report links here.

## What was and was not true

The per-user SQLite databases and per-user search indexes were already held in
least-recently-used caches with a cap, so the number open at once was bounded
before this change. Measured on the old code, the peak was exactly the cap
(256 databases, 128 search indexes) and never higher. This change did not fix an
unbounded count. What it fixed:

- **Background walks flushed the hot set.** The header backfill, the preview
  backfill and the derived-index rebuild visit every account. Each visit moved
  the account to the front of the cache and evicted the oldest entry, so one
  pass replaced everything live traffic had warmed, and then held the cap's worth
  of descriptors (about 1,300 at the default cap) for as long as the pass ran.
- **A held database could be closed under its user.** `OpenUser` returned a bare
  pointer. Another request opening a database at the cap could evict and close
  it while the first request still used it. A test on the old code
  (cap 2, hold one database, open two more, query the held one) fails with
  `sql: database is closed`.
- **The search index cache had no key.** Its cap of 128 was fixed in code.

Now every use of a database or index holds a reference. Eviction skips entries in
use, and an open at the cap with every entry in use waits for a release, so the
cap is a true limit. Background walks borrow a database per batch (backfills) or
per account (rebuild) without promoting it, and the last release closes a
database the walk had to open. Shutdown closes everything and does not wait for
references, so a leaked reference cannot hang it.

The leader's per-account sweeps (orphan users, orphan mail, ghost trees, aged
send-log, vacation, reminder and device-link keys, orphan grants, the usage
recompute) and the two reconcile functions that run before Raft starts read
only Pebble and `system.db`. A test counts opens during each and asserts none.

Not changed: `WithIdleTimeout` sets an idle time that nothing reads (observed,
left alone), and the SQLite connection pool size is unchanged.

Open-file cost of a backfill pass is now tiny, but it is not free in time: a
pass opens each account's database once per batch instead of finding it cached,
and the search rebuild opens each index once. The figures below show what that
cost on this machine.

## Descriptors per open database and index

`go run ./scripts/startupbench -fdprobe 100` opens 100 user databases and 100
search indexes, uses each once (a write and a read), and counts `/dev/fd`:

| Item | Descriptors each |
|------|------------------|
| User SQLite database, after one write and one read | 3.00 (db, `-wal`, `-shm`) |
| User SQLite database, after four concurrent reads | 6.25 to 6.93 (the pool keeps extra connections, each with its own descriptors) |
| Search index, one document and one search | 2.00 |
| Search index, six documents and one search | 2.07 |

So the old comment "about three file descriptors" was right for a quiet
database and low by about a factor of two under concurrent use. A search index
holds fewer than a database on this machine. Larger indexes keep more segment
files, which was not measured beyond six documents.

**Sizing `RLIMIT_NOFILE`.** Take the two caps and multiply by the worst case,
then add the listeners, connections and Pebble:

    open files > 7 x max_open_user_dbs + 3 x max_open_search_indexes
                 + connections + Pebble (a few hundred) + 256 spare

With the defaults (256 and 128) that is about 2,200 plus connections. Raising
`storage.max_open_search_indexes` is only worth it when
`bongo_search_index_evictions_total` climbs steadily.

## Method

Machine: Apple Mac15,8 (MacBook Pro, M3 Max, 16 cores, 64 GiB), macOS 27.2.1
(build 26B131), APFS, Go 1.27.4 darwin/arm64, base commit `2dfa725` (v0.18.0)
plus this change. Raise `ulimit -n` first (the runs used 65,536).

Linux ext4 figures are still to come. On macOS `fsync` is `F_FULLFSYNC`, which is
slow, and the rebuild times below are dominated by it; do not read them as
Linux numbers. Each figure is one run. Run-to-run spread on this machine was
large (the 1,500-account seed took 17 and 33 minutes in two runs, the rebuild 11
to 17 minutes), so use the descriptor counts, which did not vary, and treat the
times as indicative only.

Commands:

    go build -o startupbench ./scripts/startupbench
    ./startupbench -accounts 1500 -msgs 3 -dir DIR -keep -observe 1s -phases ""   # seed
    ./startupbench -accounts 1500 -dir DIR -reuse -keep -observe 30s              # measure
    ./startupbench -accounts 10000 -msgs 0 -dir DIR -keep -observe 1s -phases ""
    ./startupbench -accounts 10000 -dir DIR -reuse -keep -observe 30s

The harness builds the data directory through the real agent (single node, server
role, accounts through `auth.CreateUser`, messages through `store.DeliverMail`;
bcrypt at minimum cost while seeding only), then starts the agent over it three
ways: a clean restart (marker present), a full rebuild (marker removed), and one
header plus preview backfill pass with the batch pause set to zero over rows
marked pending. Descriptors are sampled every 50 ms. Open counts are the
managers' own counters.

"Before" is v0.18.0 with only counters and the pause setter added, built from
`git archive` of the base commit. "After" is this change. Both ran on the same
seeded directory for 10,000 accounts; for 1,500 accounts "before" ran on a
directory seeded by the first batch and "after" on one seeded again from the same
generator (the first "after" run, before one reopen was removed from the
backfill, took 16m40s for the rebuild and 9m58s for the pass; the figures below
are the final code).

## Results

### 1,500 accounts, 3 messages each (4,500 messages), default caps (256, 128)

| Phase | Version | Ready after | Peak descriptors | SQLite opens, peak open | Search opens, peak open |
|-------|---------|-------------|------------------|-------------------------|-------------------------|
| Clean restart | before | 2.8 s | 1,306 | 1,500, 256 | 0 |
| Clean restart | after | 2.3 s | 40 | 738, 2 | 0 |
| Full rebuild | before | 10 m 52 s | 1,060 | 1,813, 256 | 1,500, 128 |
| Full rebuild | after | 11 m 49 s | 41 | 3,452, 2 | 1,500, 1 |
| One backfill pass | before | 6 m 19 s | 786 | 3,000, 256 | |
| One backfill pass | after | 12.0 s | 23 | 3,000, 1 | |

Baseline before start was 6 descriptors (23 for the standalone pass). The clean
restart's open counts include the start-of-run header and preview backfill
passes, which walk every account.

### 10,000 accounts, no seeded mail (a few hundred hold a welcome message), default caps

Seeding took 18 min 54 s. The accounts carry no mail so the rebuild and pass
time is account walking, not message indexing.

| Phase | Version | Ready after | Peak descriptors | SQLite opens, peak open |
|-------|---------|-------------|------------------|-------------------------|
| Clean restart | before | 2.7 s | 626 | 181, 181 |
| Clean restart | after | 1.8 s | 40 | 6,816, 2 |
| Full rebuild | before | 8 m 21 s | 1,166 | 383, 256 |
| Full rebuild | after | 5 m 54 s | 41 | 972, 2 |
| One backfill pass | before | 5 m 21 s | 784 | 20,000, 256 |
| One backfill pass | after | 4 m 25 s | 26 | 20,000, 1 |

Reading these:

- Peak descriptors during startup and background passes fall from 600 to 1,300
  to about 40, independent of account count, and the peak open count of
  databases falls from the cap to 1 or 2 (search indexes from 128 to 1).
- Ready time on a clean restart did not get worse and was not meaningfully
  better. Time to ready after a full rebuild is dominated by writing the search
  and SQLite indexes; the 1,500-account figures differ by about 1 minute either
  way and the 10,000-account no-mail figure improved, all within the run-to-run
  spread seen on this machine. No claim is made that the rebuild is faster.
- The cost is opens: the same walk now opens more databases (backfill: once per
  batch per account, 20,000 for 10,000 accounts across both passes; the old code
  opened the same number but kept 256 open). Opening runs the schema statements,
  so the clean restart does more work in the background after it is ready.
  A later change could skip accounts with nothing pending without opening them.

## Known follow-ups

- Backfill passes reopen every account's database once per batch, whether or
  not it has anything pending: at 10,000 accounts that is 6,816 opens after a
  clean restart and 20,000 for one backfill pass. Skipping accounts with
  nothing pending, without opening them, is the fix.
- Only the mail rebuild (`rebuildMail`) borrows handles. Events, contacts and
  tasks rebuild through the foreground wrappers, so they can still promote
  accounts through the LRU and evict ones in use. This happens at startup only
  and stays within the caps.
- `DeleteUser` (user databases and search indexes) now holds the manager
  mutex while it removes the account's files. The hold is short and
  intentional: it stops a concurrent request from reopening the database or
  index between the close and the removal.

## Not changed or not measured

- Linux ext4: still to come.
- One run per cell; no confidence interval.
- The two caches are node-local. Nothing here is written to Raft or Pebble, no
  key or proto field was added, and mixed-version clusters are unaffected.
- `storage.max_open_search_indexes` is new (default 128, range 1 to 4096,
  restart class). The default keeps today's behaviour. It exists so an operator
  who raises `storage.max_open_user_dbs` for many active accounts can budget the
  descriptors of both caches together and raise the search cap when its eviction
  counter climbs.

## Baseline benchmark

`loadgen bench` is the fixed short benchmark that any change can be checked
against. It runs a bongo binary as a child process (it never links server
code, so the same command measures v0.17.0 and a new build), on a seeded store,
and writes a JSON report with a Markdown summary beside it.

```sh
make bench [BONGO=bin/bongo] [OUT=bench-report.json] [RUNS=2] [LABEL=dev]
make bench-compare A=baseline.json B=candidate.json
```

`make bench` builds `bin/bongo` first when `BONGO` is not given. The same thing
without make:

```sh
go run ./scripts/loadgen bench --target-allow 127.0.0.1 --test-domain bongo.test \
  --bench-bongo-bin ./bongo --bench-dir /var/tmp/bongo-bench \
  --bench-label v0.19.0 --bench-runs 2 --bench-out bench-report.json
```

`--bench-dir` must be empty or absent and outside any git repository; it holds
the seeded mail, a generated self-signed certificate and a 0600 session secret
(the secret reaches the server through its environment, never its arguments)
and is removed afterwards unless `--bench-keep` is given or the run failed.

### What a run does

1. Writes a single-node server-role config on loopback with only keys that
   v0.17.0 and later builds both accept (a test pins the key list), on ports
   picked once. A single node stores its own Raft address, so every run restarts
   on the same ports.
2. Seeds once with the existing seed code (default 20 accounts x 25 messages in
   the default size mix, 500 messages over SMTP), appends one 4 KiB and one 1
   MiB message to a dedicated account for the fetch pass, waits for the server
   to deliver and index everything, stops it cleanly and keeps the bytes.
3. For each run, from a fresh copy of those bytes: clean start timed from exec
   to `/metrics` and the IMAP greeting both answering, an idle wait, then SMTP
   offered at 100 messages a second for 10 s (above what any build here
   delivers, so the run measures the server) with IMAP clients, DAV clients, the
   delivery probe and a 2 s `/metrics` sampler beside it. The clients and the
   probe start 3 s earlier and end with the SMTP load. Then a wait until the
   server has delivered and indexed what it accepted, the fetch pass, a clean
   stop and a walk of the data directory, and a second start with the
   `derived-indexes.clean` marker removed (the rebuild start) for idle readings.

### What each figure means

| Figure | How it is computed |
|---|---|
| Delivered messages a second, index keeping up | Messages the SMTP generator got accepted, over the time from the first send until the pipeline spool (every file under `spool/` except `quarantine/` and `error/`), `bongo_queue_depth` and `bongo_search_index_backlog` were all empty on four looks 250 ms apart. The backlog gauge alone is not enough: when the indexer queue is full the server indexes inline and the gauge stays low. |
| Drain | The part of that window after the last message was accepted. |
| Search lag, delivery delay | The delivery probe: one message every 2 s to its own account, timed until visible over IMAP and until found by SEARCH. Under this burst the lag is the index backlog. |
| IMAP login and command latency, DAV latency | The `clients` summary (p50, p95, p99). Its histogram buckets are powers of two, so a quantile can read up to 2x high and moves in steps of 2x. DAV uses Basic auth with a password check on every request, so its login is the first authenticated request of each DAV client (`dav_login`); the other DAV operations are its commands. |
| Fetch small, large | 200 repeats of `UID FETCH BODY.PEEK[]` of the 4 KiB and the 1 MiB message on one connection after 10 discarded warm-ups; exact p50 and p99 from the raw samples. |
| Startup, clean and rebuild | Time from exec to ready (above). The rebuild start re-indexes all mail before it listens, so it grows with the store. |
| Resident memory, open files | During the load from the sampler (avg and max), and idle after each start, from `process_resident_memory_bytes` and `process_open_fds`. If the server did not expose them the benchmark reads the process from the operating system and the report names the source. |
| Raft writes, FSM applies, WAL fsyncs per message | Growth of `bongo_raft_apply_seconds_count`, `bongo_raft_fsm_apply_seconds_count` and `bongo_pebble_wal_fsync_seconds_count` between a scrape before the SMTP load and one after the drain (one process lifetime), over accepted messages. The window also holds the probe's and the clients' writes. A counter that went backwards, or no accepted message, gives "not measured" with the reason, never a number. |
| Disk | A walk of the benchmark's own data directory after the clean stop (the US-S1 classifier): allocated and apparent bytes, files, bytes per message, the ratio to the raw seeded bytes, and each component. It includes the fixed cost of an empty node; docs/storage.md separates that out and has the shape study. The benchmark does not call `loadgen storage`, which measures the tree it was built from, not the binary under test. |

The report's `figures` are the median of the runs (the mean when there are two);
`runs` holds each run.

### Agreement between runs

After the runs, every figure that report-compare gates is compared between each
pair of runs with the report-compare rule (within `--bench-threshold` percent,
10 by default; 0 against 0 agrees, 0 against anything else does not, a figure
one run lacks does not). The report lists every figure that disagrees under
`agreement.disagree`, sets `runs_agree`, and the summary says "runs do not
agree on: ...". The command then exits 5. There is no noise floor and nothing is
tuned to make runs agree. Other work on the machine, and the 2x steps of the
clients' latency buckets, make runs disagree; run the benchmark when the
machine is quiet, and read an agreeing run as evidence, not a disagreeing one as
a verdict.

### Checking a change against a baseline

`report-compare` reads two reports (a load-test report or a benchmark report)
and `--report-compare-gate regression` fails (exit 5) only on a figure worse by
more than the threshold, a figure one report lacks, or a higher error rate.
Each figure carries a direction (lower is better for latency, memory, open
files, disk and per-message counts; higher for throughput); a figure with no
direction counts as worse. The default gate, `agree`, is unchanged: any
difference outside the threshold, better or worse, exits 5.

### v0.17.0 against main

Both builds were measured with the same loadgen, the same plan (20 accounts x
25 messages, seed 1, 500 messages) and the same load, two runs each, one after
the other on one machine.

| | v0.17.0 | main |
|---|---|---|
| Commit | 517e6b56 | f571545f3968 |
| Machine | Apple M3 Max, 16 CPUs, macOS 27.2.1 | same |
| File system | APFS | APFS |
| Built with | Go 1.27.4 (`go build ./cmd/bongo` in a detached worktree of the tag) | same |

**Read this before the numbers.** The machine was shared with other heavy work
for the whole measurement: the load average was about 5 before the main runs
started and about 90 while the v0.17.0 runs finished. The runs of both builds disagree with
each other (28 gated figures for main, 38 for v0.17.0), so every latency and
throughput figure below is a rough indication, not a baseline to hold a change
to. The Raft write, FSM apply, fsync per message and disk figures agree between runs
of both builds; startup and idle memory and open files do not always. Linux ext4 figures are still to come, and
the benchmark must be rerun on a quiet machine, and on the Linux machine the
US-P2 target is set on, before a target is derived from it.

Figures are the mean of two runs. The command for each was
`loadgen bench --target-allow 127.0.0.1 --test-domain bongo.test --bench-bongo-bin BIN --bench-dir DIR --bench-label VERSION`
with the defaults; report files were kept outside the repository.

| Figure | v0.17.0 | main |
|---|---|---|
| Delivered messages a second, index keeping up (999 accepted) | 5.18 | 6.30 |
| Drain after the last message (s) | 183.9 | 149.5 |
| Search lag p50 / p99 (ms) | 61,499 / 170,915 | 58,983 / 136,767 |
| IMAP login p50 / p99 (ms) | 131 / 228 | 109 / 109 |
| IMAP FETCH headers p50 / p99 (ms) | 24.6 / 105.8 | 16.4 / 43.1 |
| DAV login p50 / p99 (ms) | 64.8 / 86.6 | 63.7 / 64.4 |
| DAV PROPFIND p50 / p99 (ms) | 65.5 / 275.3 | 65.5 / 157.5 |
| Fetch 4 KiB p50 / p99 (ms) | 0.303 / 11.74 | 0.344 / 5.51 |
| Fetch 1 MiB p50 / p99 (ms) | 2.02 / 50.6 | 1.65 / 17.6 |
| Startup, clean (ms) | 1,904 | 1,854 |
| Startup, rebuild (ms) | 195,338 | 211,416 |
| Resident memory during load, avg / max (MB) | 526 / 704 | 523 / 707 |
| Resident memory, idle after clean start (MB) | 70.2 | 68.0 |
| Resident memory, idle after rebuild start (MB) | 1,488 | 2,047 |
| Open files, idle after clean start | 111 | 32 |
| Open files, idle after rebuild start | 131 | 35 |
| Raft writes, FSM applies per message | 1.009, 1.009 | 1.009, 1.009 |
| WAL fsyncs per message | 3.02 | 3.02 |
| Disk, allocated bytes per message (whole node) | 1,069,297 | 1,035,635 |
| Disk, allocated over raw seeded bytes | 15.1 | 14.6 |
| Disk files | 3,119 | 3,117 |

Disk by component (allocated, main): Bleve per-user indexes 416 MiB, blobs 75
MiB, per-user SQLite 3.1 MiB, Pebble 1.5 MiB, Bleve GAL 0.26 MiB. The search
index, not the mail, is most of the disk (docs/storage.md has the shape study).
The idle memory after the rebuild start (1.5 to 2 GB for 500 messages that
include 1 MiB ones) and the rebuild start itself (over three minutes) are the
figures to watch in the storage and indexing stories; the memory difference
between the two builds is inside the noise of these runs.

report-compare of the two reports (`--report-compare-gate regression`,
baseline v0.17.0, candidate main; exit 5 because of the 10 figures marked worse):

```
101 measured results, 43 outside the 10% threshold or missing (10 worse, 33 better)
10 regressions (worse, missing or a higher error rate)
```

The 15 error counts of the two reports are compared by rate (errors over
attempts, from the attempt counts of the same report); both builds had no
errors except one unsent message in each, so no error rate differs.

Follow-up (to be scheduled in the 1.0 criteria PRD, not a task row): rerun this
baseline on a quiet machine, and on Linux ext4, until the two runs of each build
agree; until then this table is not a reference to hold a change to.

Among the headline figures it marks better: delivered a second (+21.7%), the
IMAP login and DAV login p99, fetch p99 for both sizes, and idle open files
(111 and 131 against 32 and 35, the effect of the bounded caches above). It
marks worse: idle memory after the rebuild start (+37.5%), fetch small p50
(+13.5%, 0.30 against 0.34 ms), the IMAP whole-message fetch percentiles of the
clients, server CPU and the WAL fsync percentiles (the last three move with the
load on the machine). With the runs disagreeing as described, none of
these differences should be read as a measured change between the builds.

Limits of this baseline: two runs per build; one machine; the rebuild-start and
the load figures vary run to run on a loaded machine; the plan is small so that
a run takes about ten minutes (the rebuild start dominates); POP3 is not
exercised; Linux ext4 figures are still to come.

## Raft writes and fsyncs per delivered message

The benchmark's mixed figure (above) divides the growth of the Raft counters
over a load that also holds the probe's and the IMAP and DAV clients' writes,
at about 6 to 10 messages a second, with single-recipient mail only. It cannot
say what one message costs. `loadgen bench` therefore runs a quiet delivery
cost pass on each run, after the rebuild start and the disk walk (so its
messages change no other figure): `--bench-cost-messages` messages (default 20)
sent one at a time, 2 a second, with one recipient, then again with
`--bench-cost-recipients` distinct recipients on each (default 4). The counters
are read before and after each pass and divided by the messages the generator
got accepted; the report has them under `raft_cost.single` and `raft_cost.multi`
and `report-compare` gates every one (lower is better). The pass is sequential
on purpose: concurrent load lets Pebble's WAL group commit merge fsyncs of
different messages, so a busy server shows fewer fsyncs per message than a
quiet one.

What is counted, with no tracing in production:

| Figure | Source |
|---|---|
| Raft writes | growth of `bongo_raft_apply_seconds_count` (one per `ApplyCommand`) |
| FSM applies | growth of `bongo_raft_fsm_apply_seconds_count` |
| WAL fsyncs | growth of `bongo_pebble_wal_fsync_seconds_count` (Pebble's own WAL fsync histogram) |
| `UserIndex.IndexMail` SQLite commits | `bongo_index_sqlite_commits_total`, one per committed `UserIndex.IndexMail` transaction; the delivery's header and preview writes are not counted |
| Search index Index calls | `bongo_index_bleve_batches_total`, one per successful per-user Bleve `Index` call for a mail |

The last two are not fsync counts, and neither is the whole cost of its engine.
The SQLite figure counts `UserIndex.IndexMail` only: the FSM indexer also runs
`SetMailHeaders` (its own transaction) and `SetMailPreview` (an autocommit
`UPDATE`) for every delivered mail, so a delivery makes further SQLite commits
that this figure leaves out. Per-user SQLite runs in WAL mode without a
`synchronous` pragma, so SQLite's default (FULL) syncs the WAL on every one of
those commits. The search figure counts `Index` calls: scorch introduces each
into memory and persists asynchronously, so several calls can share one bbolt
commit, and its merger adds commits of its own. No fsync count of either engine
was measured, so the WAL fsync figure undercounts the fsyncs a delivery
causes. The pipeline spool and the blob store do not fsync at all (recorded as
a durability observation in the PRD; the blob store is not changed here).

### Figures

Build 47077a1b (the base, main at the time) and the same commit with the
counters added, `loadgen` built from the changed tree for both, so the base
reports the index figures as "not exposed". Apple M3 Max, 16 CPUs, macOS
27.2.1, APFS, Go 1.27.4. On macOS Pebble's WAL sync is `F_FULLFSYNC`; Linux
ext4 figures are still to come and the fsync figures are only comparable
between runs on the same system. Two runs each, 19 messages in each pass (the
generator sends at a fixed rate, so the count varies by one), both runs
identical on every quiet-pass figure:

```sh
go build -o bongo ./cmd/bongo && go build -o loadgen ./scripts/loadgen
./loadgen bench --target-allow 127.0.0.1 --test-domain bongo.test \
  --bench-bongo-bin ./bongo --bench-dir DIR --bench-label LABEL \
  --bench-runs 2 --bench-out report.json
```

| Per delivered message | Mixed load, base | Mixed load, with counters | Quiet, 1 recipient | Quiet, 4 recipients | Quiet, per recipient |
|---|---|---|---|---|---|
| Raft writes (log entries) | 1.009 | 1.010 | 1 | 4 | 1 |
| FSM applies | 1.009 | 1.010 | 1 | 4 | 1 |
| WAL fsyncs | 3.025 | 3.029 | 3 | 12 | 3 |
| `UserIndex.IndexMail` SQLite commits | not exposed | not measured in the mixed window | 1 | 4 | 1 |
| Search index Index calls | not exposed | not measured in the mixed window | 1 | 4 | 1 |

The machine was shared with other heavy work for the whole measurement (load
average 6 to 26). The latency and throughput figures of the two builds in these
runs differ by more than the gate allows in both directions and are noise, not
a result of the change, which adds two atomic increments per delivered message
and touches no other path; the Raft, FSM and fsync figures agree between the
builds and between runs.

Reading the figures: a plain delivery is one `/__mailbox_deliver__/` Raft entry
per recipient, and each entry costs three synced Pebble writes: the log entry
(`RaftStore.StoreLogs`), the FSM's batch (mail meta, mailbox meta and mailbox
message in one `commitSyncBatch`) and the applied-index watermark
(`FSM.setAppliedIndex`). That is where 3 per entry comes from, and why a
message to 4 recipients costs 12. A forward without a kept copy writes nothing,
each copy-rule mailbox adds one entry, and a vacation reply adds one (the
`vacation/sent` record); `TestRaftWritesPerDelivery` pins these counts by
command prefix, so a write added to the delivery path fails a test and not only
a benchmark.

### Writes that were not folded into a composite command, and why

Nothing was folded in this change. Each candidate, with what it would need:

- **Several recipients and copy mailboxes in one entry.** The largest saving:
  k entries become 1 and about 3k synced writes become about 3, and a retry
  after a partial failure would stop duplicating the recipients already
  delivered. `/__mailbox_deliver__/` carries a JSON `{Meta, Flags}` payload; an
  additive field holding the extra deliveries would be ignored by an older
  binary, which would then apply only the first delivery and silently lose the
  rest. That is worse than the usual failure of an unknown command (a literal
  key), so a safe fold needs a new command prefix, which is not folding into an
  existing command. It also changes the per-command retry in the deliver stage,
  the per-recipient delivery reports, the single new-mail notice the notifier
  and indexer take from the command result, and its order against forward
  decisions and resource booking. Candidate for a later release, with the
  full mixed-version rule (upgrade every node first).
- **The vacation `sent` marker.** It is written after the reply is queued;
  moving it into the delivery command would record "sent" before sending.
- **Calendar reply and schedule inbox writes.** Conditional on iMIP mail, rare,
  and in other stores and keys.
- **The applied-index watermark** (the third sync per entry). Making it
  unsynced is unsafe: a crash that loses the watermark replays the delivery
  entry on the next start and duplicates the message under a new UID. Writing it
  in the FSM's own batch removes the sync (3 to 2 per entry) but needs the log
  index passed to every apply path. The largest fsync candidate.
- **`StoreLogs` syncing each entry separately.** One batch with one sync would
  help under concurrent load, where entries arrive together. Not changed here.
