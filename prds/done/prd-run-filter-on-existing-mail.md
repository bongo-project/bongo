# PRD: Run a mail filter on existing mail

Status: done (v0.19.0, verified 2026-12-03; prds/verification.md).
Release: **v0.19.0**, with the web search PRD (decided 2026-12-02).
Checked against `main` at `f571545f` on 2026-12-02.

## 1. Introduction / Overview

Mail filters (`/settings/rules`) run only at delivery, in the `rules` pipeline
stage (`internal/pipeline/rules/rules.go`). A user who creates a filter to tidy
their inbox, such as "Subject contains `Report Domain:` -> move to `DMARC`",
has no way to apply it to the mail already there and must find and move the
messages by hand.

What exists today:
- `POST /settings/rules/{id}/test` (`RulesHandler.TestRule`,
  `internal/web/handlers/rules.go:308`) evaluates one rule against the 100
  newest INBOX messages, reading each raw blob with `store.RawMessageBytes` and
  `rules.ParseMessage`, exactly as delivery does, and shows the match count and
  up to 10 samples. It changes nothing.
- The rule actions are `move`, `copy`, `flag`, `mark_read`, `delete`, `tag` and
  `forward` (`proto/bongo/v1/rules.proto`), 1 to 10 per rule.
- Web bulk actions already move, flag, mark read and delete stored messages
  (`MailHandler.bulkAction`, `internal/web/handlers/mail.go:917`), one Raft
  command per message.

This PRD adds "Run now": apply one saved filter to the messages of one folder
the user picks (default INBOX).

Decisions taken with the operator (2026-12-02):
- The user **picks one folder** when running; Junk, Trash, Sent and Drafts are
  allowed only when picked explicitly.
- A copy action **skips a message already in the target folder**, so a
  repeated run makes no duplicates.
- **Preview replaces the existing "Test" button**: one tool, not two.

## 2. Goals

- From a filter's page, the user can apply that filter to an existing folder
  in one action and see how many messages it changed.
- The run uses exactly the matching delivery uses, so "Test" and "Run now"
  agree with what new mail gets.
- A run can never send mail.
- A large folder cannot block the request or the node.

## 3. User Stories

### US-001: Preview, then run a filter on a folder
**Description:** As a user, I want to run a filter on a folder I choose after
seeing what it will match, so that I can tidy existing mail safely.

**Acceptance Criteria:**
- [x] The filter edit page (`/settings/rules/{id}`) has a "Run on existing
      mail" section with a folder picker (own folders; default INBOX) and a
      "Preview" button. Labels are localised (`rules.runNow`, `rules.runFolder`,
      `rules.runPreview`, `rules.runConfirm`).
- [x] Preview (`POST /settings/rules/{id}/run?folder={name}&preview=1`) shows
      the number of messages that match out of the number checked, up to 10
      samples (subject, sender, date) and the list of actions that will be
      applied, and changes nothing (test: Pebble keys under `/user/{id}/` are
      byte-identical before and after).
- [x] The preview has a "Run on {n} messages" button that posts the same
      request without `preview`.
- [x] With 16 DMARC reports and 47 other messages in INBOX and the filter
      "Subject contains `Report Domain:` -> move to `DMARC`", Run moves exactly
      the 16 reports to `DMARC` and leaves the other 47 in INBOX.
- [x] Afterwards the page shows "{n} messages changed" (`rules.runDone`) and,
      when any message failed, "{f} could not be changed" (`rules.runFailed`).
- [x] A disabled filter can be run (the user may want to tidy without turning
      it on); the run does not change `enabled`.
- [x] The route is in the authenticated, CSRF-protected `rulesGate` group and
      is listed in the CSRF router test. The `rules` feature switch
      (`disabled_features`) blocks it as it blocks the rest of the page.

### US-005: Preview replaces Test
**Description:** As a user, I want one way to see what a filter matches, so
that I am not confused by two buttons that answer differently.

**Acceptance Criteria:**
- [x] The "Test" button and `POST /settings/rules/{id}/test`
      (`RulesHandler.TestRule`) are removed; the route answers 404 (or 405).
      Its tests are rewritten against Preview, not deleted: every assertion
      they make (match count, samples, actions listed, blob read from raw
      bytes) holds for Preview with folder INBOX.
- [x] Preview is offered on the rule list wherever Test was (if anywhere), and
      on the edit page.
- [x] Unused translation keys of the Test UI are removed from every locale
      (the i18n completeness test passes); `templates.RuleTestResults` is
      removed or renamed for Preview.
- [x] Preview checks the same bounded set Run would (US-004), so its count
      equals what Run changes on an unchanged folder (test).

### US-002: Matching is the delivery matching
**Description:** As a user, I want a run to match the same messages delivery
would, so that the filter behaves the same for old and new mail.

**Acceptance Criteria:**
- [x] Each message is evaluated with `rules.ParseMessage(store.RawMessageBytes(...))`
      and `Engine.Matches(rule, ...)` (the single-rule form of the delivery
      matching, which ignores `enabled`), never MailMeta fields; `runRule`
      (`internal/web/handlers/rules_run.go`) is the one loop Preview and Run
      share; `testRuleAgainstMail` is removed with Test (US-005).
- [x] `match: any` and `match: all` rules behave as at delivery (table test
      with one rule of each kind and two messages).
- [x] `stop_processing` has no effect on a run (only one rule is run).
- [x] A message whose blob cannot be read is skipped and counted as failed, not
      as a non-match.
- [x] Split-attachment and journal-layout messages are matched on their full
      raw bytes (`RawMessageBytes` already handles this; pinned by a test with a
      split message whose attachment name is the condition).

### US-003: Action mapping for stored messages
**Description:** As a user, I want each action to do the sensible thing to an
existing message.

**Acceptance Criteria (one test each):**
- [x] `move`: `MailboxStore.MoveMessage` to the target. A target that does not
      exist is created first, as delivery does. Moving to the folder the message
      is already in does nothing.
- [x] `copy`: copies into the target, creating it if missing, and skips a
      message already in the target. A same-owner copy keeps the mail guid
      (`applyMailboxCopy`, `internal/store/mailbox.go:387`, sets
      `MailGuid: srcMsg.MailGuid`), so "already there" means the target folder
      holds a `MailboxMessage` with that guid. The run reads the target's guids
      once (one listing per target folder per run, not per message). Test: run
      a copy rule twice; the target holds each matched message once and the
      second run reports 0 changed.
- [x] A copy into the folder being run over is refused at preview (422,
      `rules.runCopySelf`), since it would match its own copies on the next run.
- [x] `flag`: adds `\Flagged`. `mark_read`: adds `\Seen`.
- [x] `tag`: adds the tags through the same path as web tagging, so the
      per-user (`MaxTagsPerUser`) and per-message caps apply; a cap failure
      counts the message as failed.
- [x] `delete`: moves to Trash, as the web delete does; in Trash itself it does
      nothing (never expunges). Delivery's `delete` rejects new mail; deleting
      stored mail permanently from a filter is out of scope.
- [x] `forward`: **never applied.** The preview says "Forward actions are not
      run on existing mail" (`rules.runNoForward`) when the rule has one; a
      test asserts the outbound queue is empty after a run of a forward rule.
- [x] Several actions apply in the rule's order; a `move` or `delete` is
      applied last for each message, so flags and tags land on the message in
      its new folder by guid (test: rule `tag:dmarc` then `move:DMARC` leaves the
      moved message tagged).
- [x] The antispam rule that only Junk or Trash targets can override Junk does
      not apply: the user picked the folder.

### US-004: Bounded runs
**Description:** As an operator, I want a run to have limits, so that one user
cannot hold a node busy.

**Acceptance Criteria:**
- [x] A run checks at most `rules.MaxRunMessages` (5000) messages, newest first;
      when the folder holds more, the result says "Checked the newest 5000
      messages" (`rules.runCapped`) and the user can run again (moved messages
      have left the folder).
- [x] A run changes at most 1000 messages per request; beyond that it stops and
      says how many are left.
- [x] One run at a time per user per node: a second request while one is
      running answers 409 with `rules.runBusy`.
- [x] Runs are charged to a per-user budget of 10 an hour (`mail.RateLimiter`,
      in memory, per node), preview included; over it 429 with Retry-After.
- [x] The request extends its write deadline (`http.NewResponseController`) to
      five minutes, as contact import does, and stops cleanly at the deadline,
      reporting the count done.
- [x] Logs carry user id, rule id, folder-free counts (checked, matched,
      changed, failed) and duration; never a subject, sender or folder name.

## 4. Functional Requirements

- FR-1: The filter page must offer a preview and a run of one saved filter
  over one own folder chosen by the user.
- FR-2: Matching must use the delivery engine on raw message bytes.
- FR-3: Actions must map to stored-message operations as in US-003; forward
  is never run.
- FR-4: Runs must be bounded in messages checked, messages changed, concurrency
  and rate.
- FR-5: The result must report checked, matched, changed and failed counts.
- FR-6: A copy must not duplicate a message already in the target folder.
- FR-7: Preview must be the only way to test a filter; the Test button goes.

## 5. Non-Goals (Out of Scope)

- Running all filters at once, or in priority order.
- Running on several folders, shared folders or All Mail.
- Running automatically when a filter is saved.
- Undo. (A run is a set of ordinary moves and flag changes; the user can move
  mail back.)
- Background jobs that survive a restart or continue after the request ends.
- Permanent deletion.
- An IMAP or Sieve-style equivalent.

## 6. Technical Considerations

- Not atomic: every message is its own Raft command(s), as in bulk actions. A
  failure part-way leaves earlier messages changed; the result reports the
  count. A repeated run is safe for move, flag, mark read, tag and delete
  (idempotent on a message that already has the outcome) and for copy (US-003
  skips messages already in the target).
- Evaluating 5000 messages reads 5000 blobs. Measure on the load-test
  fixtures; if one run of 5000 takes more than about 30 seconds, lower the cap
  rather than adding a background job.
- No Raft command, Pebble key or proto change; all writes go through existing
  `MailboxStore` and tag store paths. No mixed-version guardrail.
- Reuse `testRuleAgainstMail` (generalised to a folder and a limit) and the
  per-message operations of `bulkAction`; run `find-similar` before writing
  either loop.

## 7. Success Metrics

- The DMARC tidy-up (16 reports in INBOX to `DMARC`) takes one preview and one
  click.
- Preview counts and run counts agree on an unchanged folder.
- No mail is sent by any run (queue empty in every run test).

## 8. Open Questions

1. (Decided 2026-12-02: v0.19.0, with the web search PRD.)
2. (Decided 2026-12-02: copy skips messages already in the target.)
3. (Decided 2026-12-02: Preview replaces Test, US-005.)
4. (Decided 2026-12-03: 5000 checked and 1000 changed per run stay; a larger
   folder is run again.)

### 8.2 Candidates for later

- (US-003) Lazy folder creation uses separate mutexes in `RulesHandler` and
  `MailHandler`, so a run and a web move can race on the first create of the
  same folder. Harmless because "already exists" is tolerated (by matching
  the error text, as before).
- (US-001) The Run confirm re-runs over the folder's current contents. It is
  not bound to the previewed set, so the run's changed count can differ from
  the preview's if mail arrives or moves in between. By design: both use the
  same caps and the run reports its own counts.
