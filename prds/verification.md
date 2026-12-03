# Verification: v0.19

PRDs: `prds/active/prd-1.0-criteria.md` (the v0.19 stories US-S1 to US-S6, US-P1, US-P4 and
US-P6), `prds/done/prd-web-search-fixes.md` (US-001 to US-007) and
`prds/done/prd-run-filter-on-existing-mail.md` (US-001 to US-005). Verified 2026-12-03 on
`main` at `742959d4`, rigour `adversarial`: two opus verifiers per story group
(implementation and tests; edge cases and constraints), one for the cross-cutting
requirements across `v0.18.0..main`, and a completeness critic that combined the verdicts and
re-checked the five weakest passes. 10 agents, 0 dropped; key tests run narrowly. The v0.18
report is in git history.

## Summary

| Item | Verdict at `742959d4` | After this branch |
|------|---------|---------|
| US-S1, US-S3, US-S5, US-S6, US-P4, US-P6 | PASS | PASS |
| US-S2 | PARTIAL: no test pinned term vectors off; two index-equivalence tests had been weakened from per-term counts to term sets | PASS |
| US-S4 | PARTIAL: `pebble` and `raft_snapshots` failed the soak's 1.10x test | PASS on APFS (judged on Pebble's parts) |
| US-P1 | PARTIAL: two `make bench` runs did not agree within 10% | PARTIAL (see Gaps) |
| Web search US-001 to US-004, US-006, US-007 | PASS | PASS |
| Web search US-005 | PARTIAL: the select-all condition in the browser was checked only by grepping the JS | PASS |
| Run filter US-001 to US-003, US-005 | PASS | PASS |
| Run filter US-004 | PARTIAL: the capped message did not name the 5000; no test pinned the INFO line | PASS |
| FR-csrf, FR-admin-gate, FR-config, FR-log-components, FR-templ, FR-third-party | PASS | PASS |
| FR-write-fail, FR-locale, FR-no-sensitive-logs, FR-keys-docs | PASS with notes | see below |

Criteria: 113 PASS and 8 PARTIAL at `742959d4`; after this branch every v0.19 criterion is met
except US-P1 criterion 2.

## Gaps

### US-P1 criterion 2 (bench agreement)
- `report-compare` and the agreement check now gate only figures resting on at least 100
  samples whose latency differs by at least 0.1 ms (operator decision, 2026-12-03); the others
  are listed as informational, never dropped. A 2x regression on a well-sampled figure is still
  flagged.
- Reruns on the M3 Max (APFS): three of four comparisons agreed on every gated figure. One
  invocation disagreed on delivered messages a second (12.08 against 14.10) while other
  sessions' test runs loaded the machine (load average 9.4). The criterion stays unticked and
  the main and v0.17.0 baselines are not replaced until two runs agree on a quiet Linux
  machine (PRD 8.2). Figures and commands: `docs/performance.md`.

### Recorded in PRD 8.2, not fixed here
- Older bulk log lines in `internal/web/handlers/mail.go` still log folder names (tag names were
  removed in v0.19).
- The run-filter feature has no `docs/design` note, and the 404 an older node answers for
  `POST /settings/rules/{id}/run` is not recorded.
- New config keys (`storage.compress_blobs`, `storage.min_free_inodes`,
  `storage.max_open_search_indexes`): the notes do not say that an older binary refuses a
  config file that sets them.
- Every Linux ext4 measurement (storage report at full scale, soaks, bench agreement).

### Recorded, not gaps
- US-S2 criterion 5: search is unavailable while an index is rebuilt to the new mapping; PRD
  section 6 records why ("no users yet").
- US-S5: compression is built and off by default; it failed the latency half of decision 12.
- The S2 code landed under the unrelated commit message `test(cluster): lock the greylist
  gossip test clock` (085b4bff); history is left as it is.

## Fixed on this branch
- US-S2: `TestMailMappingKeepsNoTermVectors` and `TestIndexHoldsNoTermVectors` pin term vectors
  off; the index-equivalence tests compare per-term document and frequency counts again,
  through the postings reader.
- US-S4: the server publishes Pebble's tables and write-ahead log separately
  (`bongo_pebble_disk_bytes{part}`); the soak judges data on the 1.10x test and the log
  against the bound Pebble's configuration sets. The soak counted raft's snapshot directory
  as a snapshot; two are kept, and the figures are corrected.
- Web search: a failed folder lookup shows the search error instead of "No messages match"; a
  failed folder listing fails a bulk request with nothing written; "(no subject)" is
  translated in search results, folder lists, threads and shared folders;
  `TestSearchSelectAllBrowser` drives select-all in Chrome.
- Run filter: the capped message names the cap; `TestRuleRunLogsCountsWithoutFolder` pins the
  INFO line and keeps the folder name out of it.
- Bench: client latencies use the log-linear histogram; fetch figures are the median of five
  blocks; the minimum-sample gating rule above.

## Sweep

Each batch had a code review and a security review per task where the story required one,
with every finding fixed before merge, and failing-first proofs with `go test -overlay` for the
verification fixes. A full mutation sweep of v0.19 was not run.
