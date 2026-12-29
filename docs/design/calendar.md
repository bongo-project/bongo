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

# Recurrence limits

The rule of a stored series is whatever its writer sent, and the reminder worker expands every user's series
each minute. `internal/store/recurrence.go` therefore bounds every expansion (the limits and what each is for
are listed at the top of that file), and the walk of a rule goes only through its `cursor`; do not call the
rule library's `Between`, `After` or `Iterator` directly. A series over a limit fails with
`ErrRecurrenceLimit` and is treated like one whose rule does not parse: `ListByDateRange` shows its first
occurrence only. A caller that must not miss an occurrence uses `ListByDateRangeChecked`, as resource booking
does. A series that recurs every minute or second reaches the walk limit after months or days; everyday rules
never do.

Those limits are per series, and a user can store any number. So a series that costs close to them is refused
when it is written (`internal/store/recurrence_cost.go`): `Create` and `Update` of `EventStore` and `TaskStore`
fail with `ErrRecurrenceCost` when the walk from the start of the series to one year from now passes 20,000 slots,
or when the rule never recurs and only the library's search to the year 9999 can tell. A daily series passes for
54 years, an hourly one for two, and one that repeats every five minutes needs an end within ten weeks.
- The web answers 400, CalDAV 403 `max-instances`, an invitation card says so and a resource declines. An import
  counts the event as failed and a subscription leaves it out; after 100 refusals in one file (`CostGate`) every
  other recurring event of it is refused unchecked.
- A stored series over the limit, from an older version or grown over the years, can still be edited as long as
  its start, zone and rule stay the same apart from UNTIL and COUNT. `EventStore.Restore` skips the check and is
  only for putting back a record that was just replaced; a multi-step write asks `CheckEventCost` first.
- The check runs where the command is made, never in the FSM. A node of an older version does not make it.

A reminder pass reads only events that have a reminder (`ListWithReminders`) and spends at most one second on
each user. The next pass goes on where it stopped, so those reminders can be late but are not lost.

## Limits on calendar and contact requests

**CalDAV and CardDAV (`internal/davlimit`).** go-webdav collects a whole answer in memory
before it writes any of it, so the limits are on what the backends hand to it.
- A user runs at most 4 DAV requests at once; more wait up to 10 seconds, then get 503. The
  work of one request ends after 60 seconds.
- A PROPFIND or REPORT names at most 5,000 hrefs, 200 other elements and 10 component
  filters (403 beyond that).
- A PUT body is at most 4 MiB, and at most 16 MiB in units of `Cost`, which counts every
  property (413). Collections advertise `max-resource-size`. Objects stored before the limit
  are still served.
- Every object in an answer is charged: 64 MiB per request (507; in a multiget only for the
  hrefs that no longer fit), 128 MiB per user and 256 MiB per process (503).
- A listing reads one record at a time. When the request asks for no data, the ETag and
  length come from the stored bytes and nothing is decoded. That relies on `ical_raw` being
  written by the iCalendar encoder, as every writer does.
- Time ranges of a calendar-query are tested by `store.OccursIn`, which stops at the first
  occurrence and answers true on doubt. Never pass a time range to go-webdav: it lists every
  occurrence. A range on a VALARM is not tested.
- One user holds at most 20 MiB of the 64 MiB for request bodies.

**Occurrences.** One listing by date copies a bounded number of instances over all series of
a user (`listCloneCap`); a series that does not fit is shown by its base occurrence and
logged. The web free/busy lookup takes at most 366 days and counts against the availability
limiter. The conflict check of an invitation looks at its first 31 days.

**Published feeds.** A built feed is kept for one minute, so a change can take that long to
show. At most two are built at once. Whether the calendar is published, the token and the
password are checked on every request, before the cache. A calendar over the size limit
answers 503.

**Schedule inbox.** At most 500 items and 8 MiB per user, 64 KiB per item. A larger
invitation loses its description, attachments and X- properties; if it is still too large it
stays mail only. The id ends in a sender group (the verified sender's domain, or zeros when
nobody vouched for the sender), and an inbox that is full drops the oldest item of the
group that takes the most room. Items from an older binary form a group of their own; an
older binary reads the new ids.

## Who organises an event

- Invitations are sent only as one of the user's own addresses (`mayOrganiseAs`), checked
  again for every message in `sendInvitation`: the stored version of an event, or one
  occurrence, can name another organiser than the version being saved. A shared inbox is
  never an organiser, although its members may send as it.
- Nobody else may make the owner of a calendar the organiser of an event, because the owner's
  next edit writes to its attendees. A CalDAV PUT into a shared calendar that does so gets 403
  `valid-organizer`; so does one with attendees and no organiser. An import into a shared
  calendar drops organiser and attendees unless the importing user is the organiser.
- An invitation in a message may change a known event (update, cancel, a newer or
  per-occurrence answer) only when the message is verified to come from the organiser:
  `imip.SenderVerified` reads the Authentication-Results header the delivery stage stamped. It
  accepts `dmarc=pass`, `auth=pass` (a local author who may send as the From), or, without a
  DMARC policy, a DKIM signature of the From domain itself. Messages from local organisers
  stored before v0.23.0 have no `auth=pass`, and with `smtp.hostname` unset no message is
  verified; the card then explains why it offers no change.
