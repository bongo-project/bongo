# Load test results: the 1.0 delivery target on v0.23.0

2026-12-26. Two 30-minute runs of the 1.0 delivery target on the published v0.23.0
binary. The target and its conditions are in `docs/load-testing.md` ("Delivery with
the index keeping up"): 50 messages a second on 2 shared vCPU and 4 GB, 95% of the
mail found by search within 5 seconds, no message missing from search.

**Result: met in both runs.** The limit itself was not reached and not measured. No
IMAP, POP3 or DAV load ran beside the mail, and antivirus was off.

## Setup

| | |
|---|---|
| Server | Hetzner cx23: 2 shared vCPU, 4 GB, local disk, ext4 |
| Generator | Hetzner ccx13: 2 dedicated vCPU, 8 GB; loadgen from the v0.23.0 tag |
| Data | 1,500 mailboxes of 50 messages, seed 1, `--body-text words`, sizes 2 KB:40, 8 KB:35, 32 KB:20, 128 KB:5; the same settled copy restored before each run |
| Load | 8 KB messages at a fixed 50 a second for 30 minutes to 1,499 mailboxes in turn, plus a probe message every 5 seconds: 90,359 messages |
| Config | the same file as the Phase 63 runs; 512 open search indexes, 2,048 open user databases, antispam on |

## Results

| | Run 1 | Run 2 |
|---|---|---|
| Accepted from the load, SMTP errors | 89,999, 0 | 89,999, 0 |
| Accept to found by search p50 / p95 / p99 / maximum, seconds | 0.4 / 1.7 / 3.3 / 6.6 | 0.4 / 1.6 / 3.5 / 6.6 |
| Delivery delay p50 / p95 / p99, seconds | 0.2 / 0.9 / 1.9 | 0.3 / 0.9 / 2.5 |
| Probe messages found by search | 360 of 360 | 360 of 360 |
| Search index backlog, maximum | 11 | 8 |
| Messages waiting for delivery, maximum | 238 | 51 |
| Both backlogs empty after the load ended | within 15 s | within 15 s |
| Messages stored / found in the search indexes / missing | 165,359 / 165,359 / 0 | 165,359 / 165,359 / 0 |
| SMTP p50 / p95 / p99, ms | 11 / 57 / 123 | 11 / 57 / 123 |
| CPU, cores, average / maximum | 0.7 / 1.1 | 0.7 / 1.1 |
| Resident memory, average / maximum | 833 MB / 1,294 MB | 827 MB / 1,288 MB |

The generator offers 90,000 messages. The one that falls due as the clock stops is
not sent and is reported as unsent. The stored count is the 75,000 loaded messages plus every accepted one.
The missing count compares message ids per user between Pebble and the search indexes
of the stopped server; it does not rely on totals.

v0.17.0 delivered about 16 messages a second on this kind of server and v0.19 about
27.

## Pauses of 5 seconds

Each run had four moments of 5.0 to 5.1 seconds in which no message was accepted. The
slowest searches in the table are probably the same moments. A third run of 10 minutes with a capture of
the DNS traffic had two such pauses. Both began at a TXT query for `bongo.test` that the
provider's resolver never answered; the system's resolver (systemd-resolved) asked again
after 5 seconds. Bongo looks up the sender domain's SPF record while it accepts a
message. All test mail comes from one domain, so every message waited for the same
answer. In real traffic a lost reply holds up only mail from that domain.

## Memory

Resident memory rose from about 880 MB to 1,280 MB about 30 minutes after each start,
with about 2,000 more open files. Both runs show it at the same moment. The two
backfill jobs (headers and previews) run every 30 minutes and visit every account's
database; the likely cause is a second open connection, with its own cache, for each
database. That was not profiled. The extra connections are limited per database, so this
should level off, but runs of 30 minutes cannot show it.
