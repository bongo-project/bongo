# Verification: Administration and organisational deployments v0.17

PRD: `prds/active/prd-administration-v0.17.md`, in-scope stories US-001 to US-011 and
US-018 to US-023 (Phases D, E and F moved to v0.18). Verified 2026-11-29 on `main` at
`7271b97`, rigour `adversarial`: two opus verifiers per PRD phase (implementation and
tests; edge cases and constraints), one for the cross-cutting requirements, and a
completeness critic that broke ties. 10 agents, 0 dropped; key tests run narrowly and
passing. The previous report (v0.16) is in git history.

## Summary

| Item | Verdict |
|------|---------|
| US-001 to US-004, US-006, US-008, US-009, US-010 | PASS |
| US-019 to US-022 | PASS |
| US-005 | PARTIAL: eviction policy differs from the PRD wording, no recorded deviation |
| US-007 | PARTIAL: skip metric `bongo_disclaimer_skipped_total` untested |
| US-011 | PARTIAL: remote-agent listing not built (criterion FAIL), no recorded deferral |
| US-018 | PARTIAL: public native-speaker review issue (decision 7) not yet filed |
| US-023 | PARTIAL: client-side folder filter checked by source strings only |
| FR-csrf, FR-persist, FR-authz, FR-i18n, FR-config | PASS |
| FR-logcomp, FR-keytable, FR-mixedversion | PASS |
| TC-security, TC-atomicity | PASS |

Stories: 12 PASS, 5 PARTIAL, 0 FAIL. Cross-cutting: 10 PASS.

## Gaps

### US-005 (greylisting)
- The criterion says "1 million, oldest evicted". The shipped policy evicts pending
  triplets before known networks and drains the largest budget group among the 16
  oldest pending entries (a flood defence, `docs/greylisting.md`). Neither 8.1 nor 8.2
  records the deviation. No test asserts the one-hour sweep interval.

### US-007 (disclaimer)
- Signed and encrypted messages are left untouched (`TestLeftUntouched`), but no test
  references `DisclaimerSkippedTotal` and `DisclaimerPlan.Record` is not called from a
  test: removing the increment fails nothing.

### US-011 (service overview)
- "For the agent role, connected remote agents are listed with role and version" is
  not built: `grpc.NewAgentServer` is never started, so there is no registry, and the
  page says so (`admin.services.agentsNoRegistry`, documented in CLAUDE.md). Task 46.3
  is marked DONE, and the PRD records no deferral. The PRD's read-only checkbox is also
  unticked although the page is read-only and both verifiers passed it.

### US-018 (Brazilian Portuguese)
- Decision 7 replaces native-speaker review before release with a beta label plus a
  public review issue. The beta label ships; the issue is drafted
  (`scratchpad/ptbr/issue.md`) and waits for the operator.

### US-023 (folder search)
- `TestFolderTreeComponent` checks that `filter()`, `clear()`, `snapshot` and the aria
  names appear in `bongo-components.js`. Nothing runs the filter, so case-insensitive
  matching, ancestors staying visible, expand-on-match, the no-match message and the
  restore after clearing are untested.

### Notes (PASS with caveats)
- US-001: leader-only checking is tested by a worker-level simulation with a fake
  leadership oracle, not a three-node Raft cluster.
- US-002: the PostgreSQL tests skip without `BONGO_UPDATE_TEST_DSN` and run in CI only.

## Sweep

The invariant sweep was already run per phase as each closed (progress.md: Phase 43
2026-11-27, Phase 44 and Phase 45 2026-11-28, Phase 46 2026-11-29); Phase 47 adds a
catalogue and locale plumbing covered by `TestLocaleKeyParity`. Not repeated here. The
sweeps cover every story that passed above.

## Gaps closed (Phase 48, 2026-11-29)
- US-005: decision 17 records the eviction policy; `TestGreylistSweepIntervalIsOneHour` and
  `TestRunSweepRemovesExpiredKeepsLive` pin the hourly sweep.
- US-007: `TestSubmissionDisclaimerSkipMetric` counts each skipped kind once through SMTP
  submission; fails with the increment or the `Record` call removed.
- US-011: decision 18. Server nodes accept agent registrations when `agent_server.enabled` is
  set (registration only, mTLS), and `/admin/services` lists the agents registered with that
  node with role and version. smtp agents are refused at registration, because deposit is not
  served.
- US-018: public review issue opened (bongo-project/bongo#268).
- US-023: `TestFolderTreeBrowser` runs the component in headless Chrome (skips without a
  browser, so not in CI) and a folders phase in `scripts/ui-test`.
