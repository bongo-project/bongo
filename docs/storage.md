# Where the disk goes

This page measures where a Bongo node's disk goes, per component, per message
and per account, and sets the storage targets for the work that follows from
it (smaller indexes, a smaller fixed cost per account, compact message bodies,
a file layout that holds at scale). It is written from runs of
`loadgen storage`; every figure below names the command that produced it.

Nothing here changes the server. The tool is in `scripts/loadgen` and uses the
bulk loader, so it needs no running node.

## How it is measured

`loadgen storage` loads fresh scratch data directories with the bulk loader
([`docs/load-testing.md`](load-testing.md), section 6), one per shape, walks
each directory and classifies every file.

**Why the bulk loader and not a running dev node.** The `dev` role keeps its
Raft log in a temporary directory and its snapshots in memory, so its layout is
not the one a server has; and delivering a hundred thousand messages over SMTP
takes too long to repeat. The bulk loader writes through the server's own apply
code (the FSM, the delivery stage, the SQLite and Bleve indexers), into the
`server` role's layout: `pebble/`, `blobs/`, `metadata/users/{id}.db` and
`metadata/system.db`, `search/users/{id}/` and `search/gal/`. That is what this
page means by a fresh node.

**Shapes.** Five directories are loaded, each from the same plan (`--seed 1`,
the default size mix of 2 KB to 1 MB, half of the messages large enough to
carry one of eight pooled attachments):

| Shape | What it holds | Why |
|---|---|---|
| `baseline` | No accounts | The cost of the node itself |
| `empty` | Accounts with no mail | The fixed cost of an account: (empty - baseline) / accounts |
| `single` | Accounts with exactly one message | What an account's first message adds to an empty one: (single - empty) / accounts |
| `small` | Many accounts, few messages each (5,000 x 10 at full scale) | Per-account costs dominate |
| `large` | Few accounts, many messages each (50 x 2,000 at full scale) | Per-message costs dominate |

The marginal cost of a message in a shape is what is left after the baseline
and every account's fixed cost, divided by the messages. One account alone
would be lost in the noise (Pebble tables are shared), so the fixed cost is
always measured over many and divided.

**Classes.** Every path is classified by where it sits in the data directory:
`blobs` (the fan-out directories count with the files), `pebble`, `sqlite_user`
(the main file), `sqlite_user_wal` and `sqlite_user_shm`, `sqlite_system`,
`bleve_user`, `bleve_gal`, `spool`, `raft_snapshots`, `markers` and `other`.
Nothing is dropped, so the classes always sum to the total. For every file the
walk records the apparent size and the allocated size (blocks times 512, what
`du` counts), and files and directories (inodes are files plus directories).
It does not follow symlinks, and a file with several hard links counts once,
by device and inode (Raft snapshots are Pebble checkpoints, which link the
tables).

**Three walks of each shape.** `open` is taken after the index worker has
drained and before the stores close, so the SQLite `-wal` and `-shm` files
exist: it is the state a running server is in. `closed` is after the clean
close, which checkpoints the WAL away; this is "as left". `compacted` is after
Pebble was reopened, flushed and compacted over its whole range. Pebble as left
is dominated by its write-ahead log and level 0 tables; the compacted figure is
where it settles, and is the one the targets are set from.

**Raft log and spool.** The loader applies every command at Raft index 0, so it
writes no Raft log, and a walk would truthfully show none. A server writes one
log entry per command, in the same Pebble database (key prefix `_raft/log/`).
The tool therefore records the loader's commands to a side file and replays
them as log entries 1 to n through the server's own `RaftStore` into a scratch
Pebble directory, and measures that. The spool holds mail only while it is in
flight (accepted but not yet delivered), so it is empty after a load and reads
zero.

**Compression estimate.** Every blob is read, compressed in memory with the
standard library's `compress/flate` (default level) and with zstd
(`github.com/klauspost/compress/zstd`, default level), decompressed and compared.
Compressed sizes are also rounded up to whole blocks, because a 2 KB blob still
takes 4 KB: that is the saving a disk would see. Speeds are per thread, from
the time each call took. Nothing is written back.

**Bleve comparison.** The documents the FSM handed to the indexer for the first
accounts of the large shape are captured while the load runs, and the tool
builds throwaway indexes from them under variants of the server's mapping:
the current one, body `Store` off, term vectors off, and body and subject
`Store` off with term vectors off (the likely end state of the index work). The
mapping is read back from a loaded index, not copied, so the server's mapping
is not touched. Each variant is built batched (as the loader writes) and one
document at a time (as the server writes), and its size is taken as closed and
again after the index was reopened and left to finish its merges ("settled").
The comparison uses the settled size: scorch merges segments in the background,
so a size taken at the moment of closing depends on which merges happened to be
running.

## Commands

The quick scale (100 empty accounts, 100 of one message, 200 of 10 messages,
5 of 200 messages), which took 3 minutes 45 seconds on the machine below:

```sh
make storage-report SCALE=quick OUT=storage-quick.json
```

which runs:

```sh
go run ./scripts/loadgen storage --target-allow 127.0.0.1 --test-domain bongo.test \
  --storage-scale quick --storage-out storage-quick.json
```

The run recorded as "medium" below uses the quick scale with larger shapes
(1,000 empty accounts, 1,000 of one message, 1,000 of 10 messages, 10 of 1,000
messages) and 4 workers; it took 21 minutes:

```sh
go run ./scripts/loadgen storage --target-allow 127.0.0.1 --test-domain bongo.test \
  --storage-scale quick --storage-small-users 1000 --storage-small-messages 10 \
  --storage-large-users 10 --storage-large-messages 1000 --storage-empty-users 1000 \
  --storage-single-users 1000 --storage-workers 4 \
  --storage-out storage-medium.json --storage-summary storage-medium.txt
```

The full scale (5,000 accounts of 10 messages, 50 accounts of 2,000, 1,000
empty accounts, 1,000 of one message):

```sh
make storage-report SCALE=full OUT=storage-full.json
```

At the default plan a message costs 6 to 8 times its raw size on disk (section
"Per message"), so the full scale would write about 27 GiB for the small shape
and about 45 GiB for the large one (the per-message figures times 50,000 and
100,000 messages; this is an estimate, not a measurement) and takes hours. The
tool refuses to start when the free space is below ten times the planned raw
mail of the largest shape, and removes each shape's directory after measuring
it. **The full scale was not run for this page**: on the machine below, with 58
GiB free, the tool refuses it:

```text
loadgen: storage: not enough free space: 57.85 GiB available, 71.77 GiB needed (10 times the planned raw mail)
```

Run it on a machine with the space (see "Not yet measured").

To say it plainly: **the full-scale run (5,000 x 10 and 50 x 2,000) has not been
run.** It needs about 72 GiB free. Every target on this page is set from the
medium run on APFS (macOS); a full-scale run on Linux ext4 is a follow-up, and
its figures replace these when it is done.

**Memory.** The recorded runs used 4 workers, the default of
`--storage-workers`. More workers raise the memory the load needs and make
SQLite contention likelier: the large shape needed retries on `SQLITE_BUSY`
(the tool repeats a load with half the workers when that happens), and one
load of the large shape at 8 workers was killed, most likely for lack of memory,
on the 64 GiB machine below. The peak memory of a full-scale run has not been
measured; plan for a machine with at least the memory of the one below, keep
the default 4 workers, and watch the process's resident size during the large
shape.

Flags worth knowing, all with the `storage-` prefix: `--storage-scale`,
`--storage-*-users` and `--storage-*-messages` to override a shape,
`--storage-work-dir`, `--storage-keep`, `--storage-bleve-users` (accounts whose
documents feed the Bleve comparison, default 2, 0 skips it),
`--storage-machine` and `--storage-filesystem` to record what the tool cannot
detect. The plan flags are those of `seed` and `bulk`; `--users` and
`--messages-per-user` are refused, because the shapes set them. `--body-text`
defaults to `words` here (see "Caveats"). The JSON report is the machine-readable
form (`schema_version` 1); the summary is the same figures as fixed-width tables.

## Machine and version

| | |
|---|---|
| Bongo | a build of the v0.18.0 tree (`git describe`: v0.18.0-dirty, the storage tool being the difference); the measurement uses the server's own store code, unchanged |
| Go | go1.27.4 darwin/arm64 |
| Machine | Apple M3 Max, 16 CPUs, 64 GiB memory |
| Operating system | macOS (Darwin 27.2.0) |
| File system | APFS, 4096-byte blocks (`statfs`) |
| Load | other jobs may have run on the machine during both runs, so load rates are indicative only; sizes do not depend on it |

APFS is not what a Linux server uses. It allocates nothing for a directory
(every "fan-out directories take 0 B" below is APFS), syncs with `F_FULLFSYNC`,
and may differ from ext4 or XFS in how it rounds small files. **Linux ext4
figures are still to come** for everything that depends on the file system:
block rounding, directory blocks and inode use.

Two runs are recorded. The "quick" run is `make storage-report SCALE=quick`
above; the "medium" run is the second command. Figures are from the medium run
unless a sentence says quick. The quick run agrees with it within a few percent
(the single-message shape differs more: 100 accounts draw a different sample of
message sizes than 1,000 do). Sizes are allocated bytes (what the disk
holds), taken after Pebble was compacted, unless they say "as left".

## Figures

### Fixed cost of an account

| Per account | Medium (1,000 accounts) | Quick (100 accounts) |
|---|---|---|
| With no mail, as left | 1.44 KiB | 2.28 KiB |
| With no mail, compacted | 0.74 KiB | 1.32 KiB |
| Per-user files of an account with no mail | 0 | 0 |
| First message added to an account with no mail | 1.02 MiB, 5.0 files, 7.3 inodes | 1.18 MiB, 5.1 files, 7.9 inodes |

An account with no mail owns no SQLite file and no Bleve index: both are made
when its first message arrives. Its whole cost is its Pebble keys (a profile,
five mailbox records and an address record, 0.58 KiB before compression) and
its share of two shared files (`system.db` 0.34 KiB, the GAL index 0.22 KiB).
The first guess of the targets, under 100 KB, is therefore already met by more
than a factor of 100.

The first message is where an account becomes expensive. Of the 1.02 MiB it adds
in the medium run (a message of 79.5 KiB on average), 836 KiB is its Bleve index
(3 files and 2 directories), 128 KiB is its SQLite file (1 file; the cost is the
same whatever the message), 79 KiB is the message's blob and 0.2 KiB its Pebble
keys. Two fixed costs inside that, measured on their own in the same runs:

- One per-user Bleve index under the current mapping is 260 KiB in 2 files with
  no document in it, and 264 KiB in 3 files with a single one-line message.
- One per-user SQLite file is 128 KiB at its first message, and grows by about
  0.8 KiB for each message after (9.36 MiB for 10 accounts of 1,000 messages).

So an account with any mail pays about 390 KiB before the mail itself is
counted, and 7.3 inodes.

### Per message

| Shape | Single (1,000 x 1) | Small (1,000 x 10) | Large (10 x 1,000) |
|---|---|---|---|
| Messages | 1,000 | 10,000 | 10,000 |
| Raw mail (before trace headers) | 79.5 MiB | 703.2 MiB | 739.0 MiB |
| Disk (less the empty node) | 1.00 GiB | 5.42 GiB | 4.56 GiB |
| Disk per message | 1044.8 KiB | 567.9 KiB | 477.6 KiB |
| Disk per account | 1.02 MiB | 5.55 MiB | 462.5 MiB |
| Disk to raw mail | 12.83x | 7.89x | 6.31x |
| Files per message | 5.01 | 1.40 | 1.01 |
| Inodes per message | 7.26 | 1.63 | 1.03 |
| Files per account | 5.0 | 14.0 | 1005.6 |
| Inodes per account | 7.3 | 16.3 | 1033.2 |

Command: the medium run. As left, before Pebble is compacted, the same figures
are within 0.1% (568.2, 478.0 and 1045.9 KiB per message). "Raw mail" is the
sum of the generated message sizes, before the trace headers the delivery stage
adds; the ratio is disk over that. The quick run gave 555.3 KiB and 7.92x for
200 x 10, 497.3 KiB and 6.31x for 5 x 200, and 1205.1 KiB and 11.33x for 100 x 1.
One earlier quick run of the large shape gave 7.05x: the Bleve indexes of a
load are left with whatever merges were unfinished when the loader closed them,
so the as-left size of that class moves by up to about 12% from run to run. The
settled sizes in the Bleve comparison below do not.

Where a message's disk goes (marginal cost: the shape less the empty node and
less every account's fixed cost, per message, compacted):

| Per message | Small | Large |
|---|---|---|
| Bleve index (per-user) | 484.4 KiB | 402.5 KiB |
| Blobs | 70.4 KiB | 73.9 KiB |
| SQLite (per-user) | 12.8 KiB | 0.96 KiB |
| Pebble | 0.21 KiB | 0.21 KiB |
| Raft log (replayed, not in the walk) | 0.35 KiB | 0.29 KiB |
| Raw message (for reference) | 72.0 KiB | 75.7 KiB |

The Bleve index is 85% of the disk of a message in both shapes, and the blobs
about 13%. The SQLite figure of the small shape is the account's 128 KiB spread
over its 10 messages. The Raft log is not part of the node's directory in a
steady state (see below), so it is not in the total.

The classes of the whole directory, closed, in the medium run:

| Class | Small: files | Small: allocated | Large: files | Large: allocated |
|---|---|---|---|---|
| blobs | 10,008 (+258 dirs) | 687.15 MiB | 10,008 (+258 dirs) | 721.60 MiB |
| pebble | 9 | 5.87 MiB (2.26 compacted) | 9 | 5.95 MiB (2.06 compacted) |
| sqlite_user | 1,000 | 125.00 MiB | 10 | 9.36 MiB |
| sqlite_user_wal and _shm | 0 | 0 | 0 | 0 |
| sqlite_system | 1 | 384 KiB | 1 | 48 KiB |
| bleve_user | 3,000 (+2,002 dirs) | 4.62 GiB | 36 (+22 dirs) | 3.84 GiB |
| bleve_gal | 3 | 736 KiB | 3 | 264 KiB |
| spool, raft_snapshots | 0 | 0 | 0 | 0 |
| total | 14,022 files, 2,265 dirs | 5.42 GiB | 10,068 files, 285 dirs | 4.56 GiB |

**SQLite with and without the WAL.** With the stores open (the state a running
server is in) the per-user databases of the small shape are 94.00 MiB of main
files plus 226.94 MiB of `-wal` and 8.00 MiB of `-shm`: 328.94 MiB, against
125.00 MiB after the clean close checkpointed the WAL away. That is about
227 KiB of WAL for each open database after 10 messages; the large shape's 10
databases hold 45.12 MiB of WAL, about 4.5 MiB each after 1,000 messages. The
WAL goes at close, but nothing bounds it while the database is open.

### Pebble

Pebble holds the metadata. Its logical content (key plus value bytes, before
compression) in the small shape is 4.91 MiB in 27,000 keys; on disk it is 5.87
MiB as left (the write-ahead log and level 0 tables) and 2.26 MiB compacted.

| Key class (small shape) | Logical size |
|---|---|
| `/user/{id}/mail/` (message metadata) | 3295.2 KiB (337 B a message) |
| `/user/{id}/mailbox/.../msg/` | 1142.6 KiB (117 B a message) |
| `/user/{id}/mailbox/.../meta`, `mailboxid` | 369.1 KiB (0.37 KiB an account) |
| `/user/{id}/profile` | 128.9 KiB (132 B an account) |
| `/system/address/` | 94.7 KiB |
| total | 5030.6 KiB |

Pebble costs 0.21 KiB a message once compacted, and the as-left figure is 2.6
times that because of the write-ahead log, which is why the targets use the
compacted one.

### Raft log, snapshots and spool

The bulk loader writes no Raft log, so the figures here come from replaying the
commands it applied (the medium run, through the server's `RaftStore`):

| | Per account created (empty shape) | Per message, account creation included (small) | Per message (large) |
|---|---|---|---|
| Entries | 7 | 1.70 | 1.01 |
| Payload | 0.63 KiB | 494 B | 431 B |
| On disk as left | 1.5 KiB | 793 B | 608 B |
| On disk compacted | 0.41 KiB | 349 B | 293 B |

The log is bounded in steady state. The server takes a snapshot every
`cluster.raft.snapshot_threshold` entries (default 8,192, and at the latest
every `snapshot_interval`, default 120 s), and `cluster.raft.trailing_logs`
entries are kept after it. The default for `trailing_logs` is unset, which
leaves hashicorp/raft's own 10,240 (`raft.DefaultConfig`). `compactLogs` in raft
v1.8.0 removes entries up to the lesser of the snapshot index and the last index
less `TrailingLogs`, so once the log is longer than `TrailingLogs` it is cut
back to that length at each snapshot, and it holds between 10,240 and 18,432
entries with the defaults. At 604 B an entry as left (the large shape: 5.80 MiB
over 10,070 entries) that is at most about 10.6 MiB. This is a reading of the
code, not a measurement. The comment on `TrailingLogs` in `internal/config`
(and the startup warning in `applyRaftTuning`, `internal/cluster/raft.go`) say
the log never truncates when `trailing_logs` is not below
`snapshot_threshold`. The code says otherwise: `applyRaftTuning` sets raft's
`TrailingLogs` only when the key is set, so the default stays at 10,240, and
raft's `compactLogsWithTrailing` (v1.8.0, `snapshot.go`) deletes the entries up
to the lesser of the snapshot index and the last index less `TrailingLogs` at
each snapshot. This page describes what the code does; the comment and the
warning are not changed here. **To be confirmed by the soak in the story on
bounded storage (US-S4)**, which measures the log's size over time.

Raft snapshots are Pebble checkpoints that hard-link the tables; the loader
writes none, so they are not measured here.

The spool holds mail only while it is in flight (accepted and not yet
delivered). It is empty after every load, and reads zero.

### Blobs

Small shape, medium run (the large shape's blob store is alike: 10,008 files,
721.60 MiB allocated).

| | |
|---|---|
| Files | 10,008 (10,000 messages and 8 pooled attachments, which are stored once) |
| Apparent / allocated | 667.90 MiB / 687.15 MiB |
| Per-file overhead (allocated less apparent) | 19.25 MiB, 2.0 KiB a file, 2.8% |
| Fan-out directories | 257 (256 two-hex-digit directories and the staging one), 0 B on APFS |

| Size | Files | Apparent | Allocated |
|---|---|---|---|
| under 4 KiB | 3,738 | 7.66 MiB | 14.60 MiB |
| 4 to 16 KiB | 2,975 | 22.98 MiB | 28.83 MiB |
| 16 to 64 KiB | 1,835 | 57.13 MiB | 60.67 MiB |
| 64 KiB and over | 1,460 | 580.13 MiB | 583.05 MiB |

The files under 4 KiB are 37% of the files and 1.1% of the bytes, and carry
36% of the rounding overhead (6.94 of 19.25 MiB): each takes a whole block.
Rounding is 2.8% of the blob store in this mix, so packing small blobs would
save at most that much space (about 0.4% of the whole disk now); its case is the
inode count, not the bytes. What a directory costs on ext4 (one block each,
4 KiB, so about 1 MiB for the blob fan-out) is still to be measured on Linux.

**Compression estimate** (all blobs of the small shape, read once and
compressed in memory; speeds are per thread):

| | Compressed | Saving | Compressed in blocks | Saving in blocks | Compress | Decompress |
|---|---|---|---|---|---|---|
| flate (default) | 291.08 MiB | 56.4% | 312.88 MiB | 54.5% | 93 MiB/s | 184 MiB/s |
| zstd (default) | 293.28 MiB | 56.1% | 315.29 MiB | 54.1% | 123 MiB/s | 876 MiB/s |

The 8 attachment blobs (random bytes) save nothing; the 10,000 message blobs
save 56%. The two compressors save the same; zstd decompresses almost five times
as fast (1 MiB in 1.1 ms against 5.4 ms) and compresses a third faster. The
saving in blocks is what a disk would see: small blobs stay one block when
compressed, which is why it is 2 points under the apparent saving. The large
shape gives the same: zstd 56.1% and 54.2% in blocks, 127 and 893 MiB/s. **This
mix is synthetic text** (see "Caveats"): real mail with HTML and embedded images
will save less, so the figure to decide on is the one from a real corpus.

### Bleve mapping comparison

Medium run: the documents of the first 2 accounts of the large shape, 2,000
documents with 137.29 MiB of indexed text (68.7 KiB a document), built under
each variant. Sizes are allocated bytes after the index finished its merges.

| Variant (batched, as the loader writes) | Index, settled | Against current | Documents/s | Text MiB/s |
|---|---|---|---|---|
| current mapping | 782.09 MiB | 1.00x | 173 | 11.9 |
| body `Store` off | 695.37 MiB | 0.89x | 174 | 12.0 |
| term vectors off | 163.21 MiB | 0.21x | 349 | 24.0 |
| body and subject `Store` off, term vectors off | 71.86 MiB | 0.09x | 358 | 24.6 |

| Variant (one document at a time, as the server writes; first 300 documents) | Index, settled | Against current | Documents/s | Text MiB/s |
|---|---|---|---|---|
| current mapping | 101.08 MiB | 1.00x | 25 | 1.4 |
| body `Store` off | 89.54 MiB | 0.89x | 27 | 1.5 |
| term vectors off | 24.69 MiB | 0.24x | 31 | 1.8 |
| body and subject `Store` off, term vectors off | 12.13 MiB | 0.12x | 35 | 2.0 |

The quick run agrees on the ratios (0.89, 0.23 and 0.11 batched; 0.87, 0.26
and 0.15 one at a time). Findings:

- Term vectors are the large cost: switching them off alone removes 79% of the
  index. Not storing the body removes 11% on its own, and with the subject's
  store also off, on top of term vectors, the index is 0.09 of the current one.
- Indexing one document at a time is 7 times slower than the loader's batches
  (25 against 173 documents a second here). Term vectors off speeds both paths up
  (2 times batched, 1.3 times one at a time). The sizes of the two tables are not
  compared with each other: they hold different documents.
- The tool's rebuild of the "current" variant matches the loaded indexes of the
  same accounts within 0.7% (795.17 MiB against 800.75 MiB; 1.2% in the quick
  run), so the comparison is of the real thing.

### Load rates (informational)

These rates are **not the bulk loader's throughput** and must not be quoted as
it. While loading, the storage tool also records every applied command to the
Raft sidecar under one global mutex, so the workers serialise on that write;
the JSON report carries `load_rates_note` next to each shape's `load`, and the
summary's load line says the same. They are useful only to compare runs of
this tool.

Rates as recorded, medium run, 4 workers, with other jobs running on the
machine: small shape 49.9 messages/s while loading and then 265 s for the index
worker to drain; large shape 147 messages/s and 3.5 s to drain; empty accounts
about 10 per second (bcrypt dominates). For many small accounts the index
worker, not the load, is the slow part.

## Caveats

- **Bulk against the server.** The loader writes through the server's own apply
  code, but with Bleve documents in batches of 256 documents or 8 MiB, where the
  server indexes each message as it is delivered. The one-document-at-a-time
  rows above show the difference in speed. It also applies at Raft index 0, so it
  writes no Raft log or snapshot.
- **The text is synthetic.** With `--body-text words` the bodies are pseudo-words
  drawn from a 30,000-word vocabulary with a Zipf frequency (exponent 1.07),
  which gives a term dictionary and a compression ratio nearer to real mail than
  the older `random` mode (random letters, nearly every word unique, which makes
  an index far larger and text far less compressible). It is still not mail.
  Attachments are random bytes and do not compress. A check against a real
  corpus is still to come, and the compression and index figures should be read
  with that in mind.
- **The plan is text-heavy.** Message sizes are padded with body text, so the
  indexed text of a document averages 68.7 KiB against 72 to 76 KiB of raw mail:
  about nine tenths of the plan's bytes are indexed text. Real mail, where large
  messages are mostly attachments, indexes less text per byte, so the Bleve share
  of the disk here is higher than a real mailbox would show, and the ratios to raw
  mail are not a prediction for real mail. They are comparable between runs of
  this plan, which is what the targets need. The plan also reuses 8 attachments,
  so deduplication is extreme (10,008 blobs for 10,000 messages).
- **One seed, one machine, one file system.** Everything above is `--seed 1` on
  one macOS machine with APFS.
- **Pebble as left and compacted differ.** The as-left size is dominated by the
  write-ahead log and level 0 tables; the compacted one is where it settles. The
  targets below use compacted figures.
- **Allocated sizes.** Blocks times 512 as the file system reports them. On a file
  system that compresses or inlines small files (some ZFS and Btrfs setups) they
  would be smaller.

## The fixed cost of an account that has mail

The fixed cost of an account (the story after the figures above) is what an
account's SQLite file and Bleve index take before any mail is counted, and what
its WAL does. Everything here is node-local: no Raft command, Pebble key or
proto field changed, and an older binary opens the new files.

**What changed.**

- **Bleve page size.** An empty per-user index is one bbolt file, `root.bolt`.
  bbolt sizes its pages from the operating system's page size, which is 16 KiB
  on Apple Silicon (4 KiB on Linux amd64), and scorch gives it no key to
  override that. The index now sets bbolt's package-level `DefaultOptions` to
  4096-byte pages at start (`internal/store/search.go`, a process-wide setting
  of a third-party variable, like `ldapauth` and `ber.MaxPacketLengthBytes`; Bleve is
  the only bbolt user in the binary). That is where most of the 260 KiB went.
  An index made before keeps the page size in its file and still opens (a test
  rewrites one with 16 KiB pages and reopens it); only a rebuild or a new account
  gets the small file. On Linux amd64 the file was already built from 4 KiB
  pages, so this change is expected to save little there; **that figure is not
  measured**, and a kernel with larger pages (some arm64 builds use 64 KiB) would
  have given a larger file than the 260 KiB measured here.
- **SQLite page size.** A new per-user database is created with 1024-byte pages
  (SQLite's default is 4096). The schema is 23 tables and indexes, one page each,
  so it was 92 KiB before any row and is 27 KiB now. `page_size` in the DSN does
  nothing: the driver applies `_pragma` entries in lexicographic order, so
  `journal_mode(WAL)`, which writes the header and fixes the page size, runs
  first. `openSQLiteDB` makes a missing file with a short connection that sets
  `page_size` and then WAL, and the tests read the size back with
  `PRAGMA page_size`. An existing database keeps its page size. This also reaches
  `system.db` when it is first created.
- **The WAL.** `journal_size_limit` is 1 MiB and `wal_autocheckpoint` is 200 pages
  (default 1000). `journal_size_limit` alone does not bound an open database: it
  only truncates after a checkpoint has reset the log, which is why the checkpoint
  interval is lowered as well. `UserIndex.Close` runs `PRAGMA
  wal_checkpoint(TRUNCATE)` before closing, so eviction from the open-database
  cache (`storage.max_open_user_dbs`), `CloseUser` and `Close` all leave no WAL; a
  failed checkpoint is logged as `index: user database wal checkpoint on close
  failed` with the user id and error, and the database is closed anyway. SQLite
  itself deletes the WAL when the last connection closes, so the explicit
  checkpoint is the guarantee (the test holds a second connection open so that
  only the checkpoint can empty the log), not the main saving. The limit holds
  only while no reader holds an old snapshot: a long read transaction pins the log
  whatever the settings, and no test holds one. All of these are constants, not
  configuration.
- **Reads create nothing.** Reading an account that has no mail used to create
  its SQLite file and Bleve index (a web list of the inbox or a search of a new
  account called `acquire`, which opens or creates). The read paths
  (`QueryByType`, `QueryByTag`, `QueryByDateRange`, `MailPreviews`,
  `PendingPreviews`, the header-view reads `PendingHeaders`, `QueryToMe`,
  `QueryByParticipants`, `QueryByListID`, `QueryBySenders` and `ListGroups` (so
  the summary page and `/mail/view/*` create nothing), `Search`, `SearchContacts`, `SearchEvents`,
  `SearchWithRequest`) now answer empty when the file or directory is not there
  and create nothing (`acquireRead`); pinning and `Borrow` are unchanged, because
  an absent file is decided before anything is opened or pinned. The header and
  preview backfill passes walk every account in the users table, empty ones
  included; they use `BorrowRead`, which answers a nil index (nothing pending)
  for an account with no file, so a pass creates none. An earlier version of this
  change used `Borrow` there, and every empty account then gained a 27 KiB SQLite
  file at the first pass (at start and every 30 minutes);
  `TestBackfillsCreateNoDatabaseForEmptyAccount` runs both passes over an empty
  account and pins that. Writes still
  create. A test pins that an account with no mail owns no file under
  `metadata/users/` and `search/users/` after every read, and gets them on its
  first message.
- **Bleve settings.** Per-user indexes are created and opened with
  `bleve.NewUsing` and `bleve.OpenUsing` and a config (`userIndexConfig`):
  `NumPersisterWorkers` 1, which is also scorch's default, so thousands of indexes
  do not each start several workers; opening existing indexes with it gives them
  the runtime settings too. The GAL index keeps the defaults but gets the page
  size. A test pins the literal map and the page size of a new index (read with
  bbolt, which is true on any OS). `loadgen storage` builds its comparison indexes
  through `store.CreateUserIndex`, so the comparison is of what the server builds.

**What was measured and not kept.** The merge policy and the persister's nap time
were tried on one account at a time, as the server writes
(`go test` probes, `go1.27.4`, the machine below, APFS, shared with other jobs;
10 accounts, bodies of about 2 KiB, allocated bytes after close, three repeats
at 10 messages and two at 100):

| Per account | 10 messages | 100 messages |
|---|---|---|
| 4 KiB pages, defaults | 484, 516 and 546 KiB, 12.0 to 16.2 files | 14.5 and 13.6 MiB, 84 to 93 files |
| `MaxSegmentsPerTier` and `SegmentsPerMergeTask` 3 | 452, 536 and 458 KiB, 10.4 to 14.4 files | 9.1 and 12.2 MiB, 55 to 82 files |
| both 2 | 554, 484 and 407 KiB, 8.8 to 15.4 files | 10.8 and 9.0 MiB, 75 to 96 files |

A tighter plan saves between nothing and about a quarter at 100 messages, with
the spread inside one setting as large as the difference between settings, because
the merger runs on its own goroutine and the size depends on where it was when the
index closed. Documents per second did not differ beyond that spread. It also made
`TestBulkLoadBatchedIndexMatchesPerMessage` fail: that test compares term counts
of a per-message and a batched load of one plan, and those counts include deleted
documents until they merge, so a different merge plan moves them. The merge plan
therefore stays at scorch's defaults, and a zero `PersisterNapTimeMSec` was larger
(527 KiB at 10 messages, one run), so it stays at the default too. A tuned plan
would need a deterministic measurement (waiting for the merger to go idle before
closing) that this tool does not have; that is recorded as a candidate, not
claimed.

**Page size against a large account.** SQLite files of 5,000 messages in one
account: 1,724 KiB with 4096-byte pages and 1,718 KiB with 1024-byte pages;
1,000 messages 424 and 363 KiB; 10 messages 92 and 29 KiB. At 20,000 messages
6,672 and 6,807 KiB (+2%). Insert rate of 5,000 messages in three repeats
(messages per second): 4096 pages with the default checkpoint 6,267, 6,288 and
6,133; 1024 pages with the default checkpoint 7,483, 7,794 and 7,672; 1024 pages
with 200-page checkpoints 7,013, 7,114 and 4,990. The lower checkpoint interval
costs roughly 10% of the insert rate in the repeats that agree, and the smaller
page does not cost anything measurable. An earlier single run at 1,000 and 20,000
messages swung from 750 to 7,700 messages per second between identical settings,
so only the repeated figures are used.

**Eviction under the manager lock.** `UserIndex.Close` runs with the manager mutex
held, as opening does. `BenchmarkUserDatabaseEviction` (two users alternating
with `max_open_user_dbs` 1) gave 17 to 41 ms an operation without the checkpoint
and 43 to 104 ms with it on the machine while a storage run was loading it; the
runs were too noisy to say more than that the eviction is fsync-bound either way.
SQLite's own close already checkpoints and deletes the WAL, so the explicit
`TRUNCATE` adds little to what close did before. Closing outside the lock was not
done: it would touch the pin and refcount invariants that `Borrow` depends on, and
the measured cost does not justify it. Re-measure on Linux.

**Before and after, quick scale.** Commands, run from the tree before and after the
change:

```sh
go run ./scripts/loadgen storage --target-allow 127.0.0.1 --test-domain bongo.test \
  --storage-scale quick --storage-out storage-quick.json --storage-summary storage-quick.txt
```

Machine: Apple M3 Max, 16 CPUs, 64 GiB, macOS (Darwin 27.2.0), APFS with 4096-byte
blocks, go1.27.4; the machine's page size is 16 KiB (bbolt's default there). Other
jobs ran on it. Linux ext4 figures are still to come. Sizes are allocated bytes
and repeated exactly between the two runs of each side; rates are not.

| Quick scale (100 empty, 100 x 1, 200 x 10, 5 x 200) | Before | After |
|---|---|---|
| One per-user Bleve index, no document | 260.0 KiB in 2 files | 68.0 KiB in 2 files |
| One per-user Bleve index, one one-line message | 264.0 KiB in 3 files | 72.0 KiB in 3 files |
| One per-user SQLite file at its first message | 128.0 KiB | 28.0 KiB |
| Fixed cost of an account with mail (the two above) | 392 KiB (128 + 264) | 100 KiB (28 + 72) |
| Account with no mail, as left (compacted) | 2.3 KiB (1.3 KiB) | 1.8 KiB (0.8 KiB), no per-user file |
| First message (single shape), as left | 1.18 MiB, 5.1 files, 7.9 inodes | 911.5 KiB, 5.1 files, 7.9 inodes |
| Disk to raw mail, single (100 x 1) | 11.32x | 8.57x |
| Disk to raw mail, small (200 x 10) | 7.93x | 7.52x |
| Disk to raw mail, large (5 x 200) | 6.29x (second run 7.82x) | 6.30x |
| Per-user WAL, stores open, small shape | 180.6 and 181.9 MiB (200 databases) | 44.6 MiB (about 228 KiB each) |
| Per-user WAL, stores open, large shape | 20.7 MiB (5 databases) | 1.3 MiB |
| Per-user SQLite, clean close, small shape | 25.0 MiB | 7.0 MiB |

Where the figures come from: before is
`storage-quick.txt` of the tree at `f571545f` (two runs, 117.57 and 117.82 MiB for
the single shape, 1.06 GiB for the small one); after is the same command on this
change (two runs, 89.01 and 89.07 MiB, 1.01 GiB). The large shape's Bleve size as
left varies with where the merger was when the indexes closed (the second before
run was 601.5 MiB), so its ratio is not a result of this change; the settled
figures in "Bleve mapping comparison" are the ones to compare for index size.

Load rate (informational, see above). Messages per second while loading: small
shape 31.5 and 40.2 before, 42.8 and 32.4 after; single shape 9.1 and 8.1 before,
7.1 and 7.8 after. **The index worker drained the small shape more slowly in both
runs after the change** (95.6 and 77.6 s against 45.8 and 49.2 s) and the single
shape too (20.1 and 29.6 s against 11.8 and 16.6 s). A store-level probe of the
same writes (30 accounts of 10 messages, one at a time, three alternating runs of
old and new settings) gave 2.0, 3.3 and 6.5 s of SQLite and 10.8, 15.6 and 23.8 s
of Bleve for the new settings against 2.9, 12.6 and 4.5 s and 11.7, 35.6 and
22.5 s for the old: a spread of 10 times inside one setting on this machine while
other jobs ran, so it neither shows nor excludes a slowdown, and **a cause for the
slower drain was not found**. It needs a quiet machine and Linux before it is
called noise.

**Medium scale, after** (1,000 empty, 1,000 x 1, 1,000 x 10, 10 x 1,000;
`storage-medium.txt` command above, compared with the figures in "Figures"):

| Medium | Before (recorded above) | After |
|---|---|---|
| Account with no mail, as left (compacted) | 1.44 KiB (0.74 KiB) | 1.5 KiB (864 B) |
| First message: SQLite | 128 KiB | 28.0 KiB |
| First message: Bleve index (message of 79.5 KiB) | 836 KiB | 644.2 KiB |
| First message, total | 1.02 MiB | 752.2 KiB, 5.0 files, 7.3 inodes |
| Small shape, disk per message | 567.9 KiB (7.89x) | 539.8 KiB (7.50x) |
| Small shape, per-user SQLite open (main + WAL) | 329 MiB for 1,000 databases (227 MiB of it WAL) | 94.6 MiB (52.5 MiB WAL) |
| Large shape, disk per message | 477.6 KiB (6.31x) | 514.4 KiB (6.80x) |
| Small shape, index drain | 265 s | 85.6 s |

The large shape is larger by 7.7%: 1,000 messages in one account leave the index
as-left to the merger, and two runs of the old code at quick scale differed by
more than that (495.5 and 616.0 KiB a message). The drain figures are from
different days and loads and are not comparable.

**Against the targets.** The account with no mail is 0.86 KiB with no per-user
file (measured in a window before any backfill pass had run; the code now creates no file in a pass either, pinned by `TestBackfillsCreateNoDatabaseForEmptyAccount`, but the report was not re-run after the fix) (target 4 KiB, pinned by `TestEmptyAccountCreatesNoPerUserFiles`). The fixed
cost of an account that has mail is 100 KiB at quick scale (28 + 72) and 96 KiB at
medium (28 + 68): at the target of 100 KiB with no margin, on arm64 APFS, and **not
measured on Linux**. Smaller bbolt pages were not tried (4 KiB is the page of a
typical filesystem block), and 28 KiB of SQLite schema is the cost of keeping all
23 tables for every account; dropping or creating tables lazily was not done. The WAL of an
open per-user database is bounded at about 200 KiB (200 pages of 1 KiB; 800 KiB for
a database made before with 4 KiB pages, below the 1 MiB limit) and is gone after
close (`TestWALEmptyAfterClose`, `TestWALBoundedWhileOpen`).

Tests: `internal/store/fixedcost_test.go`.

## The search index stores no text (US-S2)

The per-user Bleve index used to store and term-vector every text field, so a
message's body and subject lived three times: in the blob, in the index's
stored fields and in its term vectors. The index answers "which documents
match" and returns ids; display reads Pebble. It now keeps neither. The
mapping is `mailIndexMapping` in `internal/store/search.go`.

### The mapping

| Field group | Stored | Term vectors | Doc values | Indexed |
|---|---|---|---|---|
| mail: `subject`, `body`, `from`, `to`, `tags`, `date`, `has_attachment`, `spam_score` | no | no | no | yes, as before |
| contact: `display_name`, `email` | yes (`SearchContacts` returns them) | no | no | yes |
| contact: `phone`, `company` | no | no | no | yes |
| event: `title` | yes (`SearchEvents` returns it) | no | no | yes |
| event: `description`, `location`, `start_time`, `end_time` | no | no | no | yes |
| GAL index (`email`, `display_name`) | yes, unchanged | unchanged | unchanged | unchanged |

`Index` and `IncludeInAll` are untouched, so what is matched, and what the
`_all` field holds, is as before. The mapping carries a comment that a sort,
facet or highlighter needs `Store` and doc values back and a new
`store.MailIndexMappingVersion`.

**What was checked, and the result.** A field needs term vectors only where a
query matches phrases or positions.

| Path | Query | Needs term vectors |
|---|---|---|
| Web search (`SearchManager.Search`) | a query string | only for a quoted phrase (`"a b"`, `subject:"a b"`) |
| IMAP SEARCH TEXT (`buildBleveQuery`, `SearchWithRequest`) | a query string | only for a quoted phrase |
| IMAP SEARCH SUBJECT, FROM, TO, BODY, other headers | `MatchQuery` | no |
| Participants (`/search?participant=`) | SQLite, never Bleve | no |
| Contact and event search | a query string | only for a quoted phrase |
| GAL search | `PrefixQuery` | no |
| Highlighting, sorting, facets | none anywhere (a search of `internal/`, `cmd/` and `scripts/` for sort, facet and highlight use found none) | no |

So the only user of term vectors was a quoted phrase typed by a user. No
existing test used one. Keeping term vectors on `body` and `subject` for it
would keep most of the index (term vectors alone were 79% of it, see "Bleve
mapping comparison"), so phrases are served another way:

- **A phrase is an all-words match** (`withoutPhrases`, `internal/store/search_mapping.go`).
  Every user-text query (web search, contact search, event search, and any
  query string inside the IMAP request) is parsed, and each phrase becomes a
  match of all its words, in the same field with the same analyzer. A phrase
  therefore finds everything it found before, and may find more.
- **Behaviour change, recorded here on purpose.** A quoted phrase now matches
  its words in any order and anywhere in the field. A negated phrase
  (`-"a b"`) now excludes every message holding both words anywhere, which is
  more than it excluded. A parse error is returned as before, wrapped.
- Not measured: what keeping term vectors on `body` and `subject` only would
  cost. The earlier comparison already bounds it, and no path above needs them.

**The contact, event and GAL mappings.** Contact and event documents share the
user's index; only the three fields the display paths read stay stored
(`display_name`, `email`, `title`), the rest are indexed only. The GAL mapping
is left as it is: both its fields are read by `SearchGAL`, its query is a
prefix query that needs no positions, and the whole index is 264 to 736 KiB
for a node, so a change would force a reset of the one global index for a
negligible saving.

### A tag change reads the blob

`IndexMailPreservingBody` carried the stored body over a tag-only re-index.
With nothing stored it cannot work, and it is gone. The two tag paths
(`UpdateMessageTags` and `BulkTagAction`) now call
`store.MailIndexContent(blobs, meta)`: one blob read and one MIME parse, the
same body extraction delivery indexing uses (the function moved out of
`internal/cluster`, which still wraps it with its log levels unchanged). If the
blob cannot be read, or there is no blob store, the handler skips its own Bleve
write and logs a warning with the user and message guid; it never indexes an
empty body over a good document. The FSM's index worker re-indexes the same
`MailMeta` write from the same blob, so the handler's write is a second write
of the same document and a tag change now costs two blob reads and parses (the
handler's and the worker's). Dropping the handler's re-index is a candidate for
PRD section 8.2.

The cost of the handler's part, measured with `BenchmarkMailIndexContent` (warm
file cache, plain text bodies, so the figure is the read, parse and text
extraction):

```sh
go test -run '^$' -bench BenchmarkMailIndexContent -benchtime 2s -count 3 ./internal/store/
```

| Message text | Per message (3 runs) | Bulk tag of 100 | Bulk tag of 1,000 |
|---|---|---|---|
| 2 KiB | 147 to 154 microseconds | 15 ms | 0.15 s |
| 20 KiB | 369 to 405 microseconds | 37 to 41 ms | 0.37 to 0.41 s |
| 100 KiB | 0.90 to 0.98 ms | 90 to 98 ms | 0.90 to 0.98 s |
| 1 MiB | 6.2 to 6.5 ms | 0.62 to 0.65 s | 6.2 to 6.5 s |

The bulk endpoint has no cap on `message_ids`, so a bulk tag of N messages does
N reads and parses inside one request. That is noted, not changed: a cap would
be a new config key and is outside this story.

### Existing indexes are rebuilt once

An index keeps the mapping it was created with, so a rebuild alone would change
nothing. The mapping version is the file `{data_dir}/search/users-mapping-version`
(current: 2; absent means 1). It is a file, not a Pebble key, so it never
travels in a snapshot to a node whose indexes it says nothing about.

- A fresh install (no file, no index directory) writes the current version, so
  the bulk loader's data directories are current and are not wiped.
- On the first start of this version, `checkDerivedIndexes` finds the version
  stale, logs `fsm: rebuilding derived indexes: search mapping changed` with the
  old and new versions, discards every per-user index (it waits for pinned ones,
  closes the open ones and replaces the directory; nothing is served from the old
  indexes, so their disk goes at once) and rebuilds from Pebble and the blobs.
  This happens even when the clean-shutdown marker matches.
- The rebuild also re-indexes contacts and events into Bleve. Only the stores
  write those documents, so a wipe without it would empty compose autocomplete
  and calendar search.
- It logs `fsm rebuild: progress` (users, mails, contacts, events, elapsed)
  every 10 seconds or 10,000 messages.
- The version is marked current only at the successful end of the rebuild, so a
  crash part way rebuilds again at the next start. On a start that restores a
  snapshot the reset happens at once and the restore's own rebuild recreates the
  indexes and marks the version.
- The reset is in `checkDerivedIndexes` and never in `NewSearchManager`: an edge
  node opens the same manager and has nothing that would rebuild.

**Search is unavailable while that start-up rebuild runs, and that is
deliberate.** `checkDerivedIndexes` is synchronous and runs before any listener
opens, so no index answers anything during any rebuild. Serving from the old
index until the new one is complete would need both on disk at once and a swap,
and there are no users yet to protect (PRD section 6): the old index is
discarded instead.

Rebuild rate, `BenchmarkRebuildDerivedIndexes` (10 accounts of 100 messages of
20 KiB of words, so 1,000 messages a pass; reset, then the whole rebuild,
including SQLite and one Bleve document at a time):

```sh
go test -run '^$' -bench BenchmarkRebuildDerivedIndexes -benchtime 3x -count 2 ./internal/cluster/
```

The two runs gave 25.8 and 11.5 messages/s (38.8 s and 86.7 s a pass). The
machine was shared with other jobs and the two runs differ by a factor of 2, so
the range is what to read: for the medium shape's 10,000 messages that is about
6.5 to 15 minutes of start-up. The rebuild indexes one document at a time; the
bulk loader's batches were 7 times faster per document in the earlier
comparison, and batching the rebuild is the way to shorten this. It is not
done here.

### Figures

Machine and version as in "Machine and version" above: Apple M3 Max, macOS,
APFS, go1.27.4 darwin/arm64, a build of the main tree with this change
("after") against a build of the main tree without it ("before"). **Linux ext4
figures are still to come.** "Before" for the medium run is the run recorded
above; "before" for the quick run is a fresh run of the unchanged tree, made
for this story. The "after" figures are:

```sh
make storage-report SCALE=quick OUT=storage-quick-after.json
go run ./scripts/loadgen storage --target-allow 127.0.0.1 --test-domain bongo.test \
  --storage-scale quick --storage-small-users 1000 --storage-small-messages 10 \
  --storage-large-users 10 --storage-large-messages 1000 --storage-empty-users 1000 \
  --storage-single-users 1000 --storage-workers 4 \
  --storage-out storage-medium-after.json --storage-summary storage-medium-after.txt
```

The quick run took 3 minutes 24 seconds (4 minutes 57 seconds before); the
medium run took 30 minutes.

**Disk, medium run, compacted:**

| | Before | After |
|---|---|---|
| Small shape (1,000 x 10): disk to raw mail | 7.89x | 2.85x |
| Small shape: disk per message | 567.9 KiB | 205.4 KiB |
| Small shape: Bleve per message (marginal) | 484.4 KiB | 121.9 KiB |
| Small shape: `bleve_user` class | 4.62 GiB | 1.16 GiB |
| Large shape (10 x 1,000): disk to raw mail | 6.31x | 1.37x |
| Large shape: disk per message | 477.6 KiB | 103.5 KiB |
| Large shape: Bleve per message (marginal) | 402.5 KiB | 28.5 KiB |
| Large shape: `bleve_user` class | 3.84 GiB | 277.88 MiB |
| Single shape (1,000 x 1): disk to raw mail | 12.83x | 7.70x |
| Single shape: disk per message | 1044.8 KiB | 627.1 KiB |

The small and single shapes keep the 264 KiB a per-user index costs with no
document in it, which is why they fall less than the large shape (the fixed cost
of an account is a separate story).

**Disk, quick run (before: a fresh run of the unchanged tree):**

| | Before | After |
|---|---|---|
| Small shape (200 x 10): disk to raw mail | 7.92x | 2.88x |
| Large shape (5 x 200): disk to raw mail | 6.28x | 1.58x |
| Single shape (100 x 1): disk to raw mail | 11.30x | 6.40x |
| `bleve_user` class, small / large / single | 924.28 / 407.05 / 94.45 MiB | 234.20 / 45.45 / 43.29 MiB |

**The index against the current mapping (the target is at most 0.12x),
settled sizes of the same documents:**

| | Before | After | Ratio |
|---|---|---|---|
| Medium, batched (2,000 documents) | 782.09 MiB | 55.70 MiB | 0.071x |
| Medium, one document at a time (300) | 101.08 MiB | 10.84 MiB | 0.107x |
| Quick, batched (400) | 157.18 MiB | 14.31 MiB | 0.091x |
| Quick, one document at a time (200) | 58.02 MiB | 7.05 MiB | 0.122x |

The target is met at the medium scale. On the quick scale's 200 documents the
one-at-a-time ratio is 0.122x, 0.002 over: the sample is smaller and the fixed
260 KiB of an index weighs more in it.

**What the report shows now, and what it does not.** The storage tool takes the
"current" mapping from a loaded index, so after this change "current" is the new
mapping and the switches of the mapping comparison (body store off, term
vectors off) are already off: its four variant rows are one mapping and read
1.00x. Their documents/s differ by up to 4.5 times between identical mappings
(58 against 263 documents/s batched in the medium run) because the machine was
shared with other jobs while it ran, so **the variant rows' speeds are not to be
quoted**. The comparison's cross-check (loaded indexes against the tool's
rebuild) read 8.2% (medium) and 22.3% (quick), outside its 5% bound: the loader
closes an index with unmerged segments, and a smaller index settles by a larger
share. The settled column above is the comparable one.

**Indexing speed.** The only like-for-like figures are the two quick runs, made
on the same shared machine, current mapping, settled: batched 137 documents/s
before and 347 after (2.5 times); one document at a time 11 before and 35 after
(3.2 times). The medium run before recorded 173 and 25; its after figures (58
and 14, with the noise above) are not comparable.

All of this is on APFS; ext4 will differ in block rounding and in how Scorch's
merges settle.

## The file layout holds at scale (US-S6)

Before this story a node kept blobs at `data/blobs/{2 hex}/{sha256}` (256
directories), per-user SQLite at `data/metadata/users/{user_id}.db` with its
`-wal` and `-shm`, and per-user Bleve at `data/search/users/{user_id}/`, all in
one directory each. At 100 million blobs that is about 390,000 files in each
blob directory, and 1 million users put 3 million entries in one metadata
directory. This section records what changed, what it costs and what it does not
cover. Everything here is per node: no Raft command, Pebble key or proto field
changed, and blob sync is by hash, so it does not depend on the layout.

### The layout

| Files | Path now | Path before (still read) |
|---|---|---|
| Blob | `blobs/{h[0:2]}/{h[2:4]}/{sha256}` | `blobs/{h[0:2]}/{sha256}` |
| Per-user SQLite | `metadata/users/{b}/{user_id}.db`, `-wal`, `-shm` | `metadata/users/{user_id}.db...` |
| Per-user Bleve | `search/users/{b}/{user_id}/` | `search/users/{user_id}/` |

`b` is the first byte of `sha256(user_id)` in hex (`store.UserBucket`): 256
buckets, hashed so the spread does not depend on how ids are generated. One
million users give about 11,700 SQLite entries and 3,900 index directories per
bucket, against 3 million and 1 million in one directory.

Directories are made when a first file needs them, never all 65,536 up front.
The legacy blob path sits in the same top directory as the new buckets: a
64-hex regular file under `blobs/aa/` is a legacy blob, a two-hex directory is a
bucket, and any other name (the `tmp` staging directory, the marker) is skipped.
So no second root and no directory removal is needed.

**What it costs.** This is arithmetic, not a measurement, and it is not an ext4
figure. With `n` blobs spread evenly over the 65,536 second-level buckets the
expected number of directories is `65,536 x (1 - e^(-n/65,536))`:

| Blobs | Second-level directories | Blobs per directory |
|---|---|---|
| 10,000 (the medium run) | 9,274 | 1.1 |
| 100,000 | 51,287 | 1.9 |
| 300,000 | 64,862 | 4.6 |
| 1,000,000 | 65,536 | 15.3 |
| 100,000,000 | 65,536 | 1,526 (390,625 before) |

On ext4 each directory is an inode and at least one 4 KiB block. At the medium
run's 10,008 blobs that is about 9,300 more inodes (0.93 for each blob) and about
36 MiB, 5.3% of that run's 687 MiB blob store. APFS allocates nothing for a
directory, so the APFS runs on this page do not show the cost at all. It does not
change the inode verdict below (bytes still run out first), and it is paid for
the gain at scale: from about 300,000 blobs every bucket exists and the cost is
fixed at 65,536 inodes and 256 MiB, while a directory holds a few thousand
entries instead of hundreds of thousands. A node that will stay small gains
nothing; the move is done now because no installation has to be migrated by hand
and a later change would have to do it on a live system.

### How it is moved, and what is safe

**Reads follow both layouts, permanently.** `Get`, `Exists`, `Stat`, `Size`,
`ModTime` and `Verify` try the new path, then the legacy one, then the new one
again (the third try covers the mover renaming the blob between the first two).
Only a not-exist error moves on. The extra stat costs only on a miss, and blob
sync's `Exists` on a missing hash is the one frequent miss. There is no switch
that turns the fallback off, and nothing outside `BlobStore` builds a data
directory path: blob sync, restore (`PutReader`), export (`FullRawMessage`), the
FSM and the GC all go through its methods. The backup format's own path
(`blobs/{aa}/{sha256}` in a backup directory) is a format, not the data layout,
and did not change.

**The blob mover** (`BlobStore.MigrateLayout`, the `storage-layout` worker, on
every node, not only the leader) walks the top directories in order and, for
each legacy file, takes the store's lock, renames it to the new path (a rename
keeps the mtime) and releases the lock. The lock is the one the dedup touch and
the GC's conditional delete already share, so the three never interleave on one
blob, and the 2026-08-30 argument still holds: a delete that wins the lock either
removes the blob (a writer's next `Put` finds none and rewrites it) or finds it
already moved and removes that copy. If a writer already made the new copy, the
mover gives the survivor the later mtime and removes the legacy one. `Delete` and
`DeleteIfNotModifiedSince` look at both paths under the lock and, in the second,
spare the blob if either copy is younger than the cutoff. The code never assumes
one copy per hash. The lock is held for one blob, never across a directory; the
pass pauses between directories and stops between them when the context ends.
A directory read while entries are renamed out of it can skip some, so the pass
repeats (at most four times) until a pass moves nothing, and only then writes
`blobs/layout-v2` (temp file and rename). The marker lets later starts skip the
walk; it is not what makes the fallback safe.

**Crash safety.** A rename is atomic on one file system. A crash leaves a blob
at its legacy path (still read), at its new path, or, if the directory entry was
not yet synced, at both (the next pass keeps one). Nothing is deleted before its
replacement exists, and the GC remains the only component that removes a blob
for being unreferenced.

**Per-user files move lazily.** A user's SQLite file or index directory moves
when it is first opened, under the manager's lock and only when it is not in the
cache, so nobody holds a handle. A background pass moves the accounts nobody
opens, one user per lock, in batches, with a pause between batches; startup time
does not grow with users. Order, for SQLite: make the bucket, rename `-wal`,
remove `-shm` (SQLite rebuilds the wal-index when no connection is open), rename
the `.db` last. The `.db` rename is the commit point: a legacy `.db` always means
"resume", so a crash after any step converges and the WAL always travels with, or
ahead of, its database. A search index moves with one directory rename. When a
file exists at both places (an operator's copy, or a downgrade and upgrade) the
bucketed one is used, a warning is logged once per kind (SQLite, search) per
process, and nothing is deleted. Such a conflict is not work left: the background
pass counts it, finishes without retrying, and logs the counts once
(`storage-layout: users found at both the legacy and the bucketed path`, with
`user_databases` and `search_indexes`). A user id
of exactly two hex characters is not supported by the search move (it would look
like a bucket); ids are generated UUIDs. `DeleteUser` removes both locations.

**Statistics.** `BlobStore.Stats` is no longer a walk that stats every blob: it
returns counters kept as blobs are written and removed, plus whether they are
known yet. A store that was empty at start knows its totals; any other is seeded
by the first walk (the `storage-layout` worker's, then every GC pass re-seeds
them). Between walks the figures are approximate: a rename that replaces an
existing file is not seen. They feed `/admin` and the Prometheus gauges and are
never used for a quota or any other decision. Before the first walk `/admin`
shows an em dash.

**The GC streams.** `BlobStore.Walk` reads one directory in chunks of 1,024
entries, so a pass holds the reference set and the orphan candidates and never
every stored hash, and `ListBlobs` and its slice of all hashes are gone from the
pass. Memory is pinned by a test that walks 5,000 blobs in both layouts with a
batch of 64 and asserts that no more than three batches (one per directory level)
were ever held, not by timing; a second test holds the GC pass itself to the
same bound (weak pointers to the walked hash strings, counted after a forced
collection at checkpoints inside the walk), so a pass that collects every hash
into a map fails it. The GC's two-pass rule, the mtime cutoff and the
re-validation against a fresh reference scan are unchanged. The walk is linear:
`go test -run '^$' -bench BlobWalk -benchtime 20x ./internal/store/` (go1.27.4,
Apple M3 Max, APFS, warm cache) gave 124.9 ms for 5,000 blobs, 234.3 ms for
10,000 and 466.6 ms for 20,000, which is 1.88x and then 1.99x for each doubling,
about 25 microseconds a blob. Extrapolated, not measured: 100 million blobs would
take about 42 minutes of walking on this machine with a warm cache; a cold cache
on a spinning disk will be slower.

### Downgrade

**An older binary cannot read this layout.** It looks for a blob only at the
one-level path, so it reports every moved message body as missing, and it opens
an empty index for every moved user. Do not run an older binary on a data
directory this version has started on. There is no tool that moves files back;
restore a backup of the data directory taken before the upgrade, or upgrade
again. No Raft state changed, so a cluster in which every node runs this version
is unaffected, and a node running an older version beside it still agrees on
every Pebble key. The release notes say the same.

### Inodes: when they run out before bytes

The storage report now divides each shape's allocated bytes by its inodes (files
plus directories), less the empty node:

| Shape (quick run, compacted, less the empty node) | Disk per message | Files per message | Inodes per message | Allocated bytes per inode | On a default ext4 |
|---|---|---|---|---|---|
| Single (100 x 1) | 386.8 KiB | 5.10 | 10.70 | 37,021 | bytes run out first |
| Small (200 x 10) | 173.4 KiB | 1.41 | 2.86 | 62,131 | bytes run out first |
| Large (5 x 200) | 115.4 KiB | 1.03 | 2.31 | 51,222 | bytes run out first |

Command, with this change in the tree (`git describe`: v0.18.0-23-gf2e0391e-dirty;
go1.27.4 darwin/arm64, Apple M3 Max, macOS, **APFS with 4096-byte blocks**, 4
workers, one run on 2026-12-02):

```sh
go run ./scripts/loadgen storage --target-allow 127.0.0.1 --test-domain bongo.test \
  --storage-scale quick --storage-out storage-quick.json --storage-summary storage-quick.txt
```

These are not comparable line by line with the medium run above: the quick scale
holds 2,000 messages in the small shape where the medium run held 10,000, and the
index work (US-S2) and the SQLite and bbolt page sizes (US-S3) landed between the
two. What this run does show is the cost of the two-level fan-out at a small store,
read straight from the class table: the small shape has 2,008 blob files and
**2,237 blob directories** (257 before the change), so about one extra inode for
each blob (0.99), and 137 SQLite and 538 index directories for its 200 accounts.
That is why inodes per message are 2.86, 2.31 and 10.70 here against 1.63, 1.03 and
7.26 in the medium run. The arithmetic table above says the same thing in general:
the extra inode per blob is about one at 10,000 blobs and falls as the store grows
(0.51 at 100,000, 0.07 at 1,000,000).

**The inode target of "Proposed targets" (at most 2 a message) is therefore not met
by this layout in a small store**, and is met only above roughly 500,000 blobs
(from the small shape's 1.86 inodes a message without blob directories, plus
`65,536 x (1 - e^(-n/65,536)) / n` for `n` blobs, which falls to 0.14 at about
465,000 blobs). Bytes still run out first on every shape by a factor of at least
2.2 (37,021 against 16,384 bytes per inode), so nothing breaks, but the move is a
bet on scale and costs a small install about 1 inode and 4 KiB (ext4) per message.

**Decision (accepted 2026-12-02): the two-level layout stays as built, and the
small-store inode target is missed on purpose.** Below roughly 500,000 blobs a
store pays about 1 extra inode and 4 KiB (ext4) for each blob; past that the
directories are shared widely enough that the target holds. An adaptive second
level (turned on only past a size threshold, for example one bucket directory per
4,096 blobs) was considered and not built: the fixed layout keeps one path rule,
and bytes still run out before inodes on every shape measured.


ext4 makes one inode for every 16,384 bytes of capacity by default
(`inode_ratio` in `/etc/mke2fs.conf`; a distribution can change it, so read the
file on the machine that is sized). A workload that allocates fewer bytes per
inode than that runs out of inodes first. The storage report now computes this
for every shape (`allocated_bytes_per_inode` and
`inodes_run_out_before_bytes_on_default_ext4` in the JSON, and a line in the
summary). On these runs every shape is far above 16 KiB per inode, so **bytes run
out before inodes** on a default ext4. The margin shrinks as the index shrinks
(see "Proposed targets"), and a store of many tiny messages (a mailing-list
archive) or of many empty accounts would be a different mix, so the guard below
exists and the figure is re-measured on ext4. These are APFS figures; **ext4
figures are still to come**.

### Low inodes

`storage.min_free_inodes` (default 100,000; 0 disables the check; restart
class) is the free-inode count below which the node refuses the same new work as
`storage.min_free_mb`: SMTP MAIL, IMAP APPEND, web compose and import, and DAV
writes. The monitor is built when either threshold is above zero and samples both
every 10 seconds, at once on start, so a node that starts without inodes refuses
at once. `min_free_mb = 0` alone therefore no longer turns the monitor off: with
the default `min_free_inodes` it keeps running on inodes. Set both to 0 to
disable it. It reads `Ffree` from `statfs`; a filesystem that reports no inode total
(btrfs, for one) is skipped, and a `statfs` error fails open, as for bytes. The
log line `storage low` carries `free_inodes` and `threshold_inodes`, and
`/admin` shows a second banner naming inodes when inodes are the short resource.
`bongo_storage_low` is 1 for either. A node already low on one resource logs
the other as it runs short (`storage low: free space below threshold too` or
`storage low: free inodes below threshold too`), and an INFO line when one
clears while the other holds; `storage recovered` comes when both have.

### Filesystem guidance

For a store of many small files on Linux:

- **ext4.** The default (`inode_ratio` 16,384, from `mke2fs.conf`) is enough for
  the mixes measured here. For many small messages or many accounts make the
  file system with more inodes: `mkfs.ext4 -i 8192` (one inode per 8 KiB) or
  `-T news` (one per 4 KiB). Inodes are fixed at `mkfs`; they cannot be added
  later. Check `df -i` beside `df`. Turn on `dir_nlink` (default in current
  e2fsprogs; `tune2fs -l DEV | grep features`) so a directory may hold more than
  65,000 subdirectories, which the 256 x 256 blob fan-out and the user buckets
  stay under, and `large_dir` (`tune2fs -O large_dir DEV`, needs kernel 4.13 or
  later) so a directory may hold more than about 10 million entries and a 3-level
  htree. Neither the blob fan-out nor the user buckets need `large_dir` at the
  sizes in "The layout"; it matters only for an install that is still on the old
  layout at the top of the range.
- **XFS.** Allocates inodes dynamically, so it does not run out of them before
  bytes (up to the `maxpct` limit, 25% of the space by default for file systems
  under 1 TiB). It is the simpler choice when inode count is the worry.
- **btrfs and ZFS** have no inode table to exhaust; `storage.min_free_inodes` is
  skipped on btrfs.

The measured files per message are in the table above (APFS, quick run after the
layout change): 5.10 for a single message on an account, 1.41 for 10 and 1.03 for
200, and inodes 10.70, 2.86 and 2.31. A capacity plan for a default ext4 is the
larger of the bytes and 16 KiB times the inodes; at 2.86 inodes a message that is
46 KiB a message, under the 173 KiB a message uses in that shape.

### Pack files: a study

The question is whether small messages should be appended to large pack files,
as Dovecot mdbox and git packfiles do, with compaction after deletes. Building
it is a separate decision; this is the case for and against, from the figures
above.

**Savings, from the medium run's blob size histogram** (small shape, 10,008
blobs; see "Blobs"). These are arithmetic on measured figures:

| | Blobs under 4 KiB | All blobs |
|---|---|---|
| Files (inodes) saved | 3,738 of 16,287 inodes in the whole directory: 23% | 10,007 (about 61%) |
| Block rounding saved | 14.60 less 7.66 MiB = 6.94 MiB, 0.13% of the 5.42 GiB disk | 19.25 MiB, 0.35% of the disk |
| Walk time of the GC | the walk is 25 microseconds a blob (the benchmark above), so 37% fewer files is 37% less of it; a pack index lookup replaces a file stat | |

The gain in bytes is rounding, and rounding is small: 0.13% of the disk for the
blobs that would be packed. The gain in inodes is real (23%, or 61% if everything
were packed) but inodes are not the scarce resource at these sizes (see above).

**Costs.** A pack index (hash to pack, offset, length) must live per node and be
rebuilt from the packs, a second store beside Pebble and SQLite. The blob store's
rule that only the GC deletes a blob, and that it deletes by content hash, turns
into compaction: dead space in a pack is only reclaimed by rewriting the pack,
under a lock shared with readers, with the same two-pass and re-validation rules
and a safe order of "write the new pack, switch the index, delete the old". Blob
sync, restore and export would read through the index, a crash between an append
and its index entry needs a recovery scan, and dedup now has to look the index
up. Every one of those is the subject of the 2026-08-30 incident class.

**Recommendation: do not build it in 1.x.** On the measured mixes it saves 0.13%
of the disk and inodes are not the limit; the work is large and sits on the one
code path that has lost a message before. Revisit if ext4 runs show inodes
running out first, or if a real corpus has far more messages under 4 KiB than the
37% of this synthetic mix. Leave it to 2.0 with object storage (open question 8),
where the blob store changes anyway.

## Proposed targets

The targets below come from the medium run on APFS; the full scale has not
been run (see "Not yet measured").

Open question 1 of the 1.0 criteria asks for the storage targets to be set from
these figures, with two first guesses to start from: disk under 2 times the raw
mail including the index, and under 100 KB for an account with no mail. These
are proposals for the operator to accept or change. Each is stated against the
default plan and this file's runs, and each story re-measures with the same
command and records before and after here.

The projections are arithmetic on the medium run, not measurements: the Bleve
share is scaled by the settled ratios above (0.092 batched, 0.12 one at a time),
keeping the 264 KiB fixed cost of an index, and the blobs by the 54.1% of zstd.

| Target | Measured now | Projected | Proposed |
|---|---|---|---|
| Disk to raw mail, few large accounts | 6.31x | 1.5x to 1.6x after the index work alone; 0.95x with zstd | at most 1.6x |
| Disk to raw mail, many small accounts (10 messages) | 7.89x | 2.1x to 2.3x after the index work alone; 1.7x with the fixed cost of an account also cut; 1.2x with zstd | at most 2.2x, then 1.8x |
| Bleve index of the same documents, against the current mapping | 1.00x | 0.09x batched, 0.12x one at a time | at most 0.12x |
| Account with no mail | 0.74 KiB compacted (1.44 as left), no per-user file | already met | at most 4 KiB, and no SQLite file or Bleve index until its first message, pinned by a test |
| Fixed cost of an account that has mail (SQLite plus Bleve, before its mail) | about 390 KiB (128 + 264), 4 files and 2 directories | | at most 100 KiB |
| Per-user SQLite WAL while open | about 227 KiB after 10 messages, 4.5 MiB after 1,000 | | at most 1 MiB, and none after close |
| Raft log on one node | at most about 10.6 MiB with the default `snapshot_threshold` and `trailing_logs` (a reading of the code, to be confirmed by the US-S4 soak) | | at most 16 MiB at the defaults, measured by a soak; snapshots measured separately |
| Blob compression (open question 6) | zstd saves 54% in blocks on synthetic text and decompresses at 876 MiB/s | after the index work the blobs are about 45% to 65% of the disk, so this is a 25% to 35% cut of it | adopt when the saving in blocks on a real corpus is at least 25% of blob bytes and a 1 MiB message still decompresses in under 5 ms; otherwise record the figures and close |
| Inodes | 1.63 a message (small), 1.03 (large), 7.3 for an active account | | at most 2 a message and 8 for an active account, whatever layout is chosen |

Reasoning, by story:

- **Disk and the index (the story on search text).** The index is 85% of a
  message's disk, and term vectors alone are 79% of the index. The first guess of
  2 times raw is met for the large shape by the index work alone and just missed
  by the small shape until the fixed cost of an account is cut. The ratios are
  those of this text-heavy plan; the ratio-to-raw targets say "at the default
  plan" for that reason, and the one that carries over to real mail is the
  Bleve-against-current ratio.
- **The fixed cost of an account.** The empty account is already 0.74 KiB, so
  the story's first criterion is a pinned test, not work. The cost that matters
  is the first message: 128 KiB of SQLite and 264 KiB of Bleve before any mail,
  which is 54% of the raw mail of an account of 10 messages. The WAL of an open
  database is unbounded today and is the largest part of the open-state disk (227
  of 329 MiB for 1,000 databases).
- **Bounded storage.** The Raft log is small per entry (about 0.6 KiB) and
  bounded by the retention; what is missing is a soak to confirm the bound and a
  measurement of snapshots.
- **Compression.** The saving is large on text, nil on attachments, and zstd
  decompresses fast enough that the read cost is small next to a disk read. It
  needs a real corpus before it is decided. Blobs under 4 KiB save nothing in
  blocks whatever the compressor.
- **The file layout.** Bytes run out before inodes at these sizes. The medium run
  held 349 KiB of disk for every inode used in the small shape and 461 KiB in the
  large one; the quick run after the layout change holds 62,131 and 51,222 bytes
  (see "The file layout holds at scale"). ext4's default of one inode per 16 KiB
  (`inode_ratio` in `/etc/mke2fs.conf`; check the value on the real machine) gives
  16 KiB, so the disk fills 2 to 4 times before the inodes do in the quick run.
  Inodes would come first only for mail of a few KiB with the index shrunk as well.
  This is computed from the APFS runs and is to be confirmed on ext4. The
  two-level blob fan-out and the user buckets were done for scale, at the cost of
  about one inode per blob in a small store (see that section); the "at most 2 a
  message" target above holds only past roughly 500,000 blobs. That miss below
  500,000 blobs was accepted on 2026-12-02 (about 1 extra inode and 4 KiB per
  blob); the second level is not made adaptive.

## Not yet measured

- **The full scale** (5,000 x 10, 50 x 2,000, 1,000 empty, 1,000 single): not
  run. It needs about 72 GiB free and was refused on the machine above for lack
  of space; a full run on Linux ext4 is a follow-up, and its peak memory is
  unmeasured (see "Memory" above). The medium run is one fifth of the small
  shape's messages and a tenth of the large shape's; the per-message figures were
  stable between the quick and medium runs (7.92x and 7.89x; 6.31x and 6.31x).
- **Linux ext4 (and XFS).** Block rounding, directory blocks, inode use and the
  cost of `fsync` there; the inode computation above, and the real cost of the
  second-level blob directories ("What it costs" in the layout section is
  arithmetic: APFS allocates nothing for a directory).
- **The layout at scale.** The walk time of 100 million blobs and a million
  accounts is extrapolated from a linear benchmark of up to 20,000 blobs; the
  mover's time on a large store and its effect on foreground latency have not been
  measured. The medium run was not repeated after the layout change; the quick run
  above is the only run with it.
- **A real mail corpus**, for the text, compression and index figures.
- **Raft snapshots and the soak**: the size of a snapshot (a Pebble checkpoint),
  how many are kept, and the log's bound over time.
- **Memory and open files** of a node holding this data. This tool measures disk.
- **Real concurrent load**: this is the state after a load, not under traffic.
