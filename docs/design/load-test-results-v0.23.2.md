# Load test results on v0.23.2: the final load test for 1.0

2026-12-30 and 2026-12-31, on the published v0.23.2 binary. v0.23.3 followed on
2026-12-30 with changes to the log page and to the headers of submitted mail only; it
was not measured.

**Summary**

- Delivery keeps up with 50 messages a second on 2 shared vCPU. 60 is the limit, and
  70 and above fall behind.
- The 1.0 delivery target (50 a second, 95% found by search within 5 seconds, none
  missing; `docs/load-testing.md`) was **met in one of three runs** on this server. The
  other two kept the rate and lost nothing, but 95% took 6.8 and 7.6 seconds. v0.23.0
  met it twice in December on a server of the same plan with a faster processor.
- Nothing was lost, including under overload.
- 25,000 clients connecting within one minute were all connected after about 5.5
  minutes, without timeouts, in both runs.
- Disk use is 1.39 times the raw mail for large mailboxes and 2.22 times for mailboxes
  of 10 messages.
- The short benchmark's runs did not agree within 10% on every gated figure.

## Setup

| | |
|---|---|
| Server | Hetzner cx23: 2 shared vCPU (**Intel Xeon, Skylake**), 4 GB, local disk, ext4 |
| Generator | Hetzner ccx13: 2 dedicated vCPU (AMD EPYC Milan), 8 GB; loadgen from the v0.23.2 bundle |
| Mail data | 1,500 mailboxes of 50 messages, seed 1, `--body-text words`, sizes 2 KB:40, 8 KB:35, 32 KB:20, 128 KB:5; the same settled copy restored before each run |
| Mail load | 8 KB messages to 1,499 mailboxes in turn, plus a probe message every 5 seconds |
| Connection data | 5,000 accounts with 5 messages of 2 KB |
| Config | the same file as the v0.23.0 runs; antispam on, **antivirus off** |

**The processor differs from the v0.23.0 runs.** The same plan was an AMD EPYC (Rome)
server in December. The provider assigns the processor, so v0.23.0 was measured again on
this server to compare the versions.

## 50 messages a second for 30 minutes

In the order in which they ran:

| | v0.23.2 | v0.23.2 | v0.23.0 | v0.23.2 | v0.23.0 | v0.23.0 on AMD (two runs) |
|---|---|---|---|---|---|---|
| Accepted from the load, errors | 89,999, 0 | 89,999, 0 | 89,999, 0 | 89,999, 0 | 89,999, 0 | 89,999, 0 |
| Accept to found by search p50, s | 0.9 | 0.9 | 0.9 | 0.9 | 0.9 | 0.4 |
| p95, s | **7.6** | **6.8** | 2.2 | 1.7 | 4.0 | 1.7 and 1.6 |
| maximum, s | 18.5 | 12.5 | 7.6 | 7.1 | 11.7 | 6.6 |
| Delivery delay p50 / p95, s | 0.6 / 6.5 | 0.6 / 4.4 | 0.5 / 1.4 | 0.6 / 1.1 | 0.6 / 2.9 | 0.2 to 0.3 / 0.9 |
| Search index backlog, maximum | 1,294 | 1,010 | 744 | 198 | 366 | 11 and 8 |
| Stored / missing from search | 165,359 / 0 | 165,359 / 0 | 165,359 / 0 | 165,359 / 0 | 165,359 / 0 | 165,359 / 0 |
| SMTP p50 / p99, ms | 37 / 238 | 37 / 238 | 31 / 205 | 29 / 205 | 31 / 221 | 11 / 123 |
| CPU, ms per message | 23.2 | 22.8 | 22.3 | 22.1 | 22.2 | about 14 |
| CPU, cores, average | 1.1 | 1.1 | 1.1 | 1.1 | 1.1 | 0.7 |
| Resident memory, maximum, MB | 1,316 | 1,304 | 1,282 | 1,293 | 1,359 | 1,294 and 1,288 |

The two versions use the same CPU per message, and their ranges for search overlap, so
these runs show no sign of a regression. Three runs against two, with a spread this
wide, cannot exclude a small one. This processor needs about 60% more CPU time per message
than the AMD one, which leaves less room for the short backlogs near the end of each
run. Their cause was not profiled. The backfill pass that runs every 30 minutes and
opens every account's database is a candidate.

## Ramp from 30 to 100 messages a second

Steps of 10 minutes, three runs. A step "keeps up" when the oldest message waiting for
the index does not keep getting older.

| Rate | Oldest message waiting for the index, maximum (runs 1, 2 and 3) | |
|---|---|---|
| 30 | at most 0.2 s | keeps up |
| 40 | at most 0.2 s | keeps up |
| 50 | 9 s, 21 s, 20 s | keeps up, with short backlogs |
| 60 | 33 s, 74 s, 51 s | the limit |
| 70 | 302 s, 591 s, 387 s | falls behind |
| 80 to 100 | 15 to 40 minutes, growing | falls behind |

| | Run 1 | Run 2 | Run 3 |
|---|---|---|---|
| Accepted | 292,117 | 277,484 | 275,404 |
| Deferred with 4xx | 19,882 | 34,515 | 36,595 |
| Rejected, timed out, connection errors | 0 | 0 | 0 |
| CPU, cores, average / maximum | 1.2 / 1.4 | 1.2 / 1.4 | 1.2 / 1.4 |
| Resident memory during the ramp, maximum | 1,786 MB | 1,935 MB | 1,906 MB |
| Everything delivered and indexed after the end | 26 min | not within 30 min | 33 min |
| Stored / missing from search | 368,028 / 0 | 353,370 / 8, counted too early | 351,275 / 0 |

From about 50,000 messages waiting for delivery the server answers with a temporary
error, and the sender tries again later. No message was refused for good.

In run 2 the count was taken after 30 minutes, while 96 accounts were still waiting for
the search index to catch up. The 8 messages are most likely among those, but the data was
overwritten before this could be checked. Run 3 waited until the catch-up had finished.

## Reconnect wave (25,000 connections)

The step of `docs/load-testing.md` section 7.4a, with an empty login cache.

| | v0.23.2, run 1 | v0.23.2, run 2 | v0.23.0 on AMD |
|---|---|---|---|
| Most connections held | 25,000 | 25,000 | 25,000 |
| All connected after | about 5.75 min | about 5.5 min | about 4.5 min |
| Timeouts | 0 | 0 | 0 |
| Closed by the TLS handshake cap | 221,136 | 223,263 | 178,998 |
| Login refused with "try again" | 82,630 | 80,709 | 76,766 |
| Resident memory, maximum | 2.4 GB | 2.4 GB | 2.4 GB |

A login is mostly CPU work, so a longer time on the slower processor is expected.
v0.23.0 was not repeated on this server for this step.

## Storage at full scale

`loadgen storage --storage-scale full`, on ext4 on a network volume. It needed 1 hour
49 minutes and at most 1.95 GB of resident memory with 4 workers.

| | 5,000 accounts x 10 messages | 50 accounts x 2,000 messages |
|---|---|---|
| Raw mail | 3.40 GiB | 7.18 GiB |
| On disk | 7.56 GiB | 9.95 GiB |
| **Disk to raw mail** | **2.22x** | **1.39x** |
| The same on v0.18.0, medium scale, APFS | 7.89x | 6.31x |
| Per message | 158.6 KiB | 104.4 KiB |
| Per account | 1.55 MiB | 203.8 MiB |
| of which blobs | 724 KiB | 147.7 MiB |
| of which search index (Bleve) | 820 KiB | 53.7 MiB |
| of which SQLite | 36 KiB | 1.8 MiB |
| of which Pebble, as left | 5.7 KiB | 0.8 MiB |
| Inodes per message | 2.32 | 1.52 |

An account without mail costs 790 bytes after compaction and no files.

Every class costs less per message in the larger mailboxes, and bytes run out long before
inodes (70 KB per inode against ext4's 16 KB). Nothing here calls for a layout change.
The bulk loader writes the index in batches; a server that indexes one message at a time
uses somewhat more. After ramp run 3, 351,275 messages in 1,500 accounts took 5.3 GB of
blobs, 3.6 GB of search index, 0.76 GB of SQLite and 0.09 GB of Pebble.

Against the proposed targets in `docs/storage.md`: large mailboxes meet 1.6x; small ones
miss 2.2x by 0.02; 2.32 inodes per message in small mailboxes is above 2, which was accepted on
2026-12-02 for stores of this size.

## Short benchmark

`loadgen bench`, two runs each, four times on the generator machine (AMD EPYC Milan, 2
dedicated vCPU) while it had no other work. US-P1 asks that two runs agree within 10%
on every gated figure. **No pair did.**

| Pair | Delivered messages a second | Gated figures that differ by more than 10% |
|---|---|---|
| 1 | 40.9, 45.0 | drain time, number of search index files, unsent messages |
| 2 | 40.4, 44.5 | number of search index files, small fetch p99, SMTP p50 |
| 3 | 43.7, 44.2 | small fetch p99 |
| 4 | 41.2, 42.8 | number of search index files, small fetch p99 |

Delivered messages a second agreed in all four. The small fetch p99 is under 1.3 ms and
moves by 0.15 to 0.4 ms. The number of index files depends on when the last merge ran.

Since 2026-12-31 these two figures are reported but not gated (`--gate-skip-noisy`,
`docs/load-testing.md`). Compared again under that rule, pairs 3 and 4 agree. Pair 1
still differs on drain time and unsent messages, and pair 2 on SMTP p50.

## Before and after the storage and performance work

| | Before | v0.23.2 |
|---|---|---|
| Delivered and indexed, 2 shared vCPU | about 16 a second (first series), about 27 (v0.19) | 50 a second, limit about 60 |
| 25,000 clients connecting | at most 13,675 connected, 485,074 timeouts (v0.19, over 20 minutes) | all connected in about 5.5 minutes, no timeouts (within 1 minute) |
| Disk to raw mail, large / small mailboxes | 6.31x / 7.89x (v0.18.0) | 1.39x / 2.22x |

The earlier delivery and connection figures come from the same server plan, where the processor
was not recorded. The v0.18.0 storage figures are from macOS at a smaller scale.

## Not measured

- The cost of antivirus scanning.
- Mail delivery with mail clients connected at the same time, on this version.
- v0.23.2 on the AMD processor.
