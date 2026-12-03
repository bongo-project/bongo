# PRD: Web search fixes and bulk actions on search results

Status: done (v0.19.0, verified 2026-12-03; prds/verification.md).
Release: **v0.19.0**, all phases (decided 2026-12-02; there is no v0.18.1,
because `main` already holds v0.19.0 work and the fixes build on `withoutPhrases`).
Until then, on v0.18.0, `subject:"Report Domain"` is the precise search.
Checked against `main` at `f571545f` on 2026-12-02 and again at `97b0a444` after
task 53.2 (search mapping without stored text or term vectors) landed.

## 1. Introduction / Overview

Searching the web UI for the DMARC reports in an inbox (`Report Domain:`)
showed that web search is hard to use and in places wrong:

1. **A search containing a stray colon returns an empty page.** The search box
   text is passed unchanged to Bleve's query-string syntax
   (`store.SearchManager.Search`, `internal/store/search.go:171`), where
   `word:` means "search the field called word". `Report Domain:` is a syntax
   error. `SearchHandler.Search` (`internal/web/handlers/search.go:65`) drops
   the error (`if err == nil`) and renders the empty results page, so the user
   cannot tell "no matches" from "search did not run".
2. **Words are OR'ed.** In Bleve's query-string syntax a bare term is optional
   ("should"), so `Report Domain` matches every message containing "report" OR
   "domain". Users expect every word to be required, as in Gmail, Outlook and
   Fastmail. Quoting (`"Report Domain"`) gives a phrase and works today.
3. **The syntax is undocumented.** No file in `docs/` describes search, and the
   search box has no hint.
4. **Search results cannot be selected.** The results template
   (`internal/web/templates/search.templ`) has no checkboxes and no bulk bar,
   so the user cannot move, flag, tag or delete what they found. The
   participant view (`/search?participant=`) already has selection and a bulk
   route (`POST /search/bulk?participant=`, `MailHandler.BulkParticipant`)
   that takes `uid:mailbox` targets.

Found while researching this PRD (verified by reading the code and probing a
real `mailIndexMapping()` index):

5. **Hits outside the five default folders are shown in the wrong folder.**
   `SearchHandler.findMessageLocation` (`search.go:117`) scans only
   `store.DefaultMailboxes`, listing every message of each, and returns
   `("INBOX", 0)` when the guid is elsewhere. A hit in a user folder (e.g.
   `DMARC`) is labelled INBOX and links to UID 0. It is also slow: every hit
   lists five whole mailboxes. Bulk actions on such a result would act on the
   wrong message, so this must be fixed before US-004.
6. **Contacts and events share the mail index** (ids `contact:` and `event:`).
   They count towards the 200-hit limit and the page count, then
   `buildSearchResult` drops them, so a page can show fewer than 50 rows and the
   page count can be wrong.
7. **`from` and `to` are keyword fields.** `from:google` and a bare `google`
   find nothing for `noreply-dmarc-support@google.com`; only the exact full
   value matches. (Kept as an open question, section 8.)

**Phrases no longer exist (task 53.2, 1.0 PRD decision 5).** Since `97b0a444`
the per-user index keeps no term vectors, and `withoutPhrases`
(`internal/store/search_mapping.go:191`) rewrites every quoted phrase into an
all-words match (any order) for web, IMAP, contact and event search. Read
`docs/design/search.md` before changing any of this. Consequences for this PRD:
- `"Report Domain"` means "both words, any order", not the exact phrase. The
  quotes still scope a field (`subject:"Report Domain"` = both words in the
  subject), which is the precise form for the DMARC case.
- `withoutPhrases` parses the query string first and returns the parse error,
  so the colon bug (1) is unchanged on `main` (probe on 2026-12-02:
  `Report Domain:` -> `parsing query string: syntax error`).
- Probe on the new mapping: `Report Domain` matches all of A (subject
  `Report Domain: ...`), B (body `a domain report`) and C (subject
  `Weekly report`); `"Report Domain"` matches A and B; `subject:"Report Domain"`
  matches A only.

Decisions already taken with the operator (2026-12-02):
- Several words: **every word must match** (AND).
- Advanced syntax (`subject:"..."`, `-word`, `+word`, quotes): **kept**, and
  text that does not parse is **searched as plain words** instead of failing.
- Selection: **per page and "select all N results"** across pages.
- Release: everything in v0.19.0, the IMAP `SEARCH TEXT` fix included.

## 2. Goals

- A search never shows an empty page because of a parse error.
- `Report Domain` returns only messages containing both words;
  `subject:"Report Domain"` only messages with both words in the subject.
- Every result links to the message in its real folder.
- The user can select results (one page or all results) and move, archive,
  flag, mark read or unread, tag, spam or delete them in one action.
- The search syntax is documented and hinted at in the UI.

## 3. User Stories

### Phase 1: Query handling (bug fix, size S)

### US-001: Unparseable search falls back to plain words
**Description:** As a user, I want a search with odd punctuation to still
search, so that a stray colon does not silently give me nothing.

**Acceptance Criteria:**
- [x] With a message whose subject is `Report Domain: nectvia.work Submitter: google.com`,
      `GET /search?q=Report%20Domain%3A` lists that message (today: empty page).
- [x] The fallback runs when parsing fails, i.e. around `withoutPhrases`
      (which parses first); the retried query goes through `withoutPhrases`
      again so the no-phrase rule still holds.
- [x] The fallback strips query-syntax characters (`: + - " ( ) ^ ~ * ? \ { } [ ] /`)
      from the text and searches the remaining words with the US-002 rules; a
      unit test on the rewrite function covers `Report Domain:` ->
      words `report`, `domain`, and `a:b:` -> words `a`, `b`.
- [x] When the input still produces a search error after fallback (e.g. the
      index is unavailable), the page shows the localised message
      `search.error` ("Search could not be run. Try different words.") and
      HTTP 200; the error is logged at WARN with user id and error class, never
      the query text.
- [x] Input that is empty after stripping (`q=:::`) shows the empty-query page,
      not an error.

### US-002: Every word must match
**Description:** As a user, I want all the words I type to be required, so that
the results are what I asked for.

**Acceptance Criteria:**
- [x] Index fixture (built with `mailIndexMapping()`): A subject
      `Report Domain: nectvia.work`; B subject `Your password resets`, body
      `a report about something`; C subject `Weekly report`.
      `q=Report Domain` returns A only (today on `main`: A, B and C).
- [x] `q="Report Domain"` returns A only (both words; any order, see
      `docs/design/search.md`). A fixture D with body `domain ... report`
      is also returned, and the test says so, so nobody mistakes quotes for an
      exact phrase.
- [x] `q=subject:"Report Domain"` returns A only; with A's words moved to the
      body instead, it returns nothing.
- [x] `q=report -domain` returns B and C only (`-` still excludes).
- [x] `q=+report` and `q=report` return the same set.
- [x] Stop words do not empty the result: `q=report of the domain` returns A
      (probe on 2026-12-02 confirms Bleve's standard analyser handles `+of +the`).
- [x] The rewrite works on the parsed query tree next to `withoutPhrases` (turn
      top-level `Should` clauses of the parsed `BooleanQuery` into `Must`, or
      equivalent), not on the raw string, and is one function used by `Search`
      and the US-005 re-run. Table-driven test: bare terms and phrases become
      required;
      terms already starting with `+` or `-` are unchanged; `field:value` and
      `field:"phrase"` are treated as one term; unbalanced quotes are closed or
      passed to US-001's fallback.

### US-003: Results show the real folder and skip non-mail documents
**Description:** As a user, I want each result to open the message in the
folder where it is, so that results in my own folders work.

**Acceptance Criteria:**
- [x] A message in a user folder `DMARC` found by search renders with folder
      label `DMARC` and links to `/mail/DMARC/{its uid}`; today it shows
      `INBOX` and UID 0.
- [x] The location comes from one call per page of hits, not a full listing of
      five mailboxes per hit: use `MailboxStore.ListGUIDMessages` (as the
      participant view does) or an equivalent guid -> (mailbox, uid) lookup.
      A test with 3 hits asserts the mailbox store is listed at most once per
      folder per request.
- [x] A guid that is in no folder (expunged, MailMeta not yet swept) is left
      out, not shown as INBOX.
- [x] Documents with ids starting `contact:` or `event:` are excluded from the
      Bleve request itself (a must-not on the id prefix, or a query restricted
      to mail fields), so a page of 50 hits shows 50 messages and the page
      count matches.
- [x] Junk and Trash hits are shown with their folder label (no behaviour
      change, pinned by a test).

### US-007: IMAP SEARCH TEXT does not use query syntax
**Description:** As a user of a desktop or phone mail client, I want a text
search with punctuation to work, so that searching `Report Domain:` from my
client finds the reports.

`internal/imap/search.go:80` passes each `TEXT` criterion to
`bleve.NewQueryStringQuery` (then through `withoutPhrases` in
`SearchWithRequest`), so a colon is a syntax error and the whole `SEARCH`
fails. RFC 3501 defines TEXT as "contains the string" in header or body, not a
query language: a client's `TEXT "a -b"` must not exclude `b`. Substring and
exact-phrase matching are not possible on the current index (no term vectors,
`docs/design/search.md`), so TEXT becomes "all the words of the argument", the
same meaning a phrase already has.

**Acceptance Criteria:**
- [x] `TEXT` becomes a `bleve.NewMatchQuery` with operator AND per text field
      (subject, body; plus from and to as keyword matches of the whole
      argument), combined as a disjunction, never a query-string query.
      `BODY` and `SUBJECT` are unchanged.
- [x] `docs/design/search.md` records that IMAP TEXT is all-words, not
      substring, and that this is accepted.
- [x] `UID SEARCH TEXT "Report Domain:"` against the US-002 fixture returns A's
      UID (and not C's) and answers OK (today: NO).
- [x] `UID SEARCH TEXT "report -domain"` does not exclude messages containing
      "domain" (a test pins that `-` is literal).
- [x] `UID SEARCH TEXT "nectvia.work"` returns A.
- [x] An integration test in `test/integration/` drives `SEARCH TEXT` with a
      colon through a real IMAP session.
- [x] Mixed criteria (`TEXT x SINCE d`) still combine as before (existing
      tests pass unchanged).

### Phase 2: Bulk actions on results (feature, size M)

### US-004: Select results on a page and act on them
**Description:** As a user, I want to tick search results and move or tag
them, so that I can tidy what I found.

**Acceptance Criteria:**
- [x] Each result row carries `data-real-mailbox` and `data-sel-key="{uid}:{mailbox}"`
      and a checkbox, exactly as the participant view's rows do; the page has
      the same bulk bar (select page, archive, move, mark read/unread, flag,
      tag, spam, delete).
- [x] The bulk bar posts to `POST /search/bulk?q={query}` with
      `targets={uid}:{mailbox}` pairs; a bare `uids` value is refused (400),
      as for the participant view.
- [x] Selecting the DMARC rows and choosing Move to `DMARC` moves exactly those
      messages; a message in another folder with the same UID is untouched
      (test with two folders sharing UID 1).
- [x] After the action, the page re-renders the same query and page (results
      that moved stay listed under their new folder; deleted ones are gone).
- [x] `POST /search/bulk` without `participant` and without `q` answers 400.
- [x] The route is inside the authenticated, CSRF-protected group; the CSRF
      router test lists it.
- [x] Targets are resolved in the session user's own keyspace only
      (`bulkSources` as today); a target naming a folder the user does not own
      writes nothing.

### US-005: Select all results across pages
**Description:** As a user, I want to act on every result of a search, not
just the visible page.

**Acceptance Criteria:**
- [x] When every row of the page is selected and the search has more results
      than the page, the bulk bar shows "Select all {N} results" (localised,
      `search.selectAll`), N being the total (at most the 200-hit cap).
- [x] Choosing it sends `all=1` with `q` instead of targets; the server re-runs
      the same search (US-001 to US-003 rules) for the session user and acts on
      every hit, at most `searchResultLimit` (200).
- [x] With 120 matching messages across three pages, Move to `DMARC` with
      `all=1` moves all 120; a test asserts no message outside the result set
      is touched.
- [x] When the total is 200 (the cap), the bar says "First 200 results" so the
      user knows there may be more (`search.selectAllCapped`).
- [x] The result set is re-computed on POST, not taken from the client: a
      message that stopped matching between page load and POST is not acted on
      (documented; accepted race in the other direction: a message that started
      matching is included).
- [x] The response states how many messages were changed
      (`search.bulkDone`, "{n} messages updated").

### Phase 3: Documentation (size S)

### US-006: Search help
**Description:** As a user, I want to know how to search precisely.

**Acceptance Criteria:**
- [x] `docs/searching-mail.md` describes: every word required; quotes group
      words for a field but do not mean "exact phrase" (words in any order);
      `-word`; `subject:`, `body:`, `from:`, `to:`, `tags:`; that `from:` and
      `to:` need the full address (until section 8 Q1 is decided); that search
      covers own folders including Junk and Trash, not shared folders; the
      200-result cap.
- [x] The search results page shows a one-line hint under the box
      (`search.hint`: "All words must match. subject:"..." searches the
      subject, -word excludes") linking to the help; every locale has the key
      (the i18n completeness test passes).
- [x] `docs/walkthrough.md` links to the new page.

## 4. Functional Requirements

- FR-1: Web search must rewrite the user's query so every bare term and phrase
  is required, keeping `-` exclusions and `field:` terms.
- FR-2: A query that Bleve cannot parse must be retried once as plain words.
- FR-3: A search error must be shown to the user and logged without the query.
- FR-4: Results must name the folder that holds the message and its real UID.
- FR-5: Non-mail documents must not occupy result slots.
- FR-6: Search results must support per-page and all-results bulk actions using
  `uid:mailbox` targets or a server-side re-run of the query.
- FR-7: The search syntax must be documented and hinted at in the UI.
- FR-8: IMAP `SEARCH TEXT` must match its argument as literal text, never as
  query syntax.

## 5. Non-Goals (Out of Scope)

- An `OR` operator. Bleve's query string has none; users can run two searches.
- Searching shared folders or shared address books.
- Raising the 200-hit cap, or result sorting other than relevance.
- Saved searches.
- Changing `from`/`to` to text fields (needs a reindex; section 8 Q1).

## 6. Technical Considerations

- The rewrite belongs in `internal/store` next to `Search`, so the web handler
  and the bulk re-run (US-005) use one function. The calendar and contact
  searches (`SearchEvents`, `SearchContacts`) use the same raw query string;
  applying US-001's fallback there too is cheap and in scope only if it is the
  same function call.
- `BulkParticipant` is the model for US-004; prefer sharing `bulkAction` with a
  search-specific `view.URL()` over a copy (`find-similar` before writing).
- US-005's `all=1` path must reuse `bulkAction`'s per-target loop; it is not
  atomic (each move is its own Raft command), as for every bulk action today;
  the response reports the count done.
- No Raft command, Pebble key or proto change. No mixed-version guardrail.
- Templ templates need `make generate`.

## 7. Success Metrics

- `subject:"Report Domain"` returns exactly the DMARC reports in the operator's
  inbox (16 on 2026-12-02); `Report Domain:` and `Report Domain` return them
  plus only messages that contain both words.
- A result in a user folder opens that message.
- Moving all DMARC reports from a search into a folder takes one action.

## 8. Open Questions

1. (Decided 2026-12-03: yes, as its own story in v0.20 together with US-P2,
   so every user is re-indexed once.)
2. (Decided 2026-12-02: all phases in v0.19.0; no v0.18.1.)
3. (Decided 2026-12-02: the IMAP fix is US-007, in v0.19.0.)
4. (Decided 2026-12-03: the cap stays at 200, the display limit.)

### 8.2 Candidates for later

- (US-004) Search pagination swaps a whole `SearchPage` into `#message-list`,
  which nests the page (a second heading and view inside the first), and a
  bulk action on a page reached that way reloads page 1, because the reload
  reads the outer view's list URL. Give the pagination links `#main-content`
  as their target, or have the reload use the URL that was last pushed.
  Folder pagination without infinite scroll has the same pattern.
- (US-004) A bulk delete of a Trash hit flags it `\Deleted` and runs
  `Expunge(Trash)`, which removes every `\Deleted` message in Trash, not only
  the selected ones (an IMAP client's flagged but unexpunged messages go
  too). Expunge by explicit UID, as `/__mailbox_expunge_uids__/` does.
- (US-005) The select-all delete confirmation is client-side only: the server
  takes `all=1` with `action=delete` without it (the route is CSRF-protected,
  so only the user's own browser can send it). A server-side confirm token
  would close this if it is ever needed.
- (US-006) The search hint sits under the results heading, not under the
  search box in the top bar, and links to the help page on GitHub (an
  external link; the fallback is the title text, with no anchor). Serving the
  page from Bongo itself would keep the link working offline.
