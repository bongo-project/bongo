# Verification: v0.18 (Administration PRD Phases D, E, F)

PRD: `prds/active/prd-administration-v0.17.md`, stories US-012 to US-017 and US-015b (Phases D,
E and F, released as v0.18). Verified 2026-11-29 on `main` at `4d65398`, rigour `adversarial`:
two opus verifiers per story group (implementation and tests; edge cases and constraints), one
for the cross-cutting requirements across `v0.17.0..main`, and a completeness critic that broke
ties. 10 agents, 0 dropped; key tests run narrowly. The v0.17 report is in git history.

## Summary

| Item | Verdict |
|------|---------|
| US-013, US-015, US-015b, US-016, US-017 | PASS |
| US-012 | FAIL: an account with an empty calendar cannot be exported (fixed, see below) |
| US-014 | PARTIAL: timing is not equalised with `auto_provision` off (recorded as decision 19) |
| FR-csrf, FR-authz, FR-i18n, FR-config, FR-logcomp, FR-keytable, FR-mixedversion, TC-security | PASS |
| FR-persist | PARTIAL: the same empty-calendar export failure |
| TC-atomicity | PARTIAL: the LDAP admin-flag sync writes the whole profile from the login path (PRD 8.2) |

Stories: 5 PASS, 1 PARTIAL, 1 FAIL. Cross-cutting: 8 PASS, 2 PARTIAL.

## Gaps

### US-012 (account export)
- `handlers.ExportCalendarICS` passed a VCALENDAR with no components to go-ical, which refuses
  to encode it ("calendar is empty"). Every account has an empty default and an empty tasks
  calendar (`CalendarStore.EnsureDefault`), so the export of a typical account ended `failed`.
  The unit tests used a fake encoder and the handler tests wired no calendars; the production
  router test logged the failure without asserting on it.

### US-014 (LDAP authentication)
- With `auto_provision` off (the default), a directory account with a wrong password costs a
  directory round trip and an unknown address does not, so timing tells a directory account
  from an unknown address. docs/ldap.md says so; the PRD did not record it.

### TC-atomicity
- `auth.LocalAuth.writeAdminFlag` (the `admin_group` sync at login) reads the profile and PUTs it
  back with only `is_admin` changed. A profile write between the read and the PUT (an admin
  disabling the account, a password change, a removed client certificate) is reverted, and a
  profile deleted in between is written back. It fires only when group membership changed.

### Recorded, not gaps
- US-013: replace mode adds the composite command `/__mailbox_expunge_uids__/` although PRD 6.2
  says no new command type (decision 20). Restore writes one message at a time rather than in
  batches, to stay inside the blob GC grace; documented in docs/backup.md.
- US-013: the restore CLI wrapper has no unit test; the route is tested end to end in the
  integration suite.
- US-012: the round trip reads the export through the importer's mbox source, not the
  `bongo-import` binary.

## Fixed on this branch
- US-012: `ExportCalendarICS` writes an empty VCALENDAR itself. `TestExportCalendarICSEmpty` and
  `TestExportAccountWithEmptyDefaultCalendars` (real calendar stores and encoder, as the agent
  wires them) fail before the fix and pass after.
- US-014 and US-013: decisions 19 and 20 in PRD 8.1.
- TC-atomicity: the admin-group sync is now the conditional command `/__profile_admin__/` (task 52.2).

## Sweep

Each batch had a code review and a security review per task, with every finding fixed before
merge (progress.md, 2026-11-29). A mutation sweep of v0.18 was not run; it is the next step if
the operator wants one before the release.
