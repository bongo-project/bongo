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
