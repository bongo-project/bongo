# Calendar subscriptions

Moved verbatim from CLAUDE.md on 2026-12-02. CLAUDE.md keeps a one-line index entry
for this note; read the note before changing the code it describes.

Calendar subscriptions add no key. A subscribed calendar is an ordinary `/user/{id}/calendar/{guid}` record
with `Calendar.subscription` set; its events are ordinary event keys under a guid derived from
(calendar, feed UID), `sub-` plus 32 hex, never the UID. The calendar is read-only for everyone, owner and
write grantees included: `calendarAccess` (web) and `resolve` / `inSubscription` (CalDAV) check the event's
STORED calendar. A leader worker (`internal/agent/calsubscriptions.go`) refreshes it; the feed is parsed
whole before any write, and the writes are convergent, not atomic (see that file's comment). Fetching goes
through `internal/netx`, whose dialer refuses non-public addresses on every connection.
