package handlers

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/icalevent"
	"github.com/bongo-project/bongo/internal/imip"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// inviteSender delivers a message the server built on a user's behalf, with
// the user's send-as, rate-limit and quota rules applied. *ComposeHandler
// satisfies it. notReached names the recipients the message did not reach.
type inviteSender interface {
	DeliverGenerated(userID, sessionEmail, from string, rcpts []string, raw []byte) (notReached []string, err error)
	// DeliverNotice is DeliverGenerated without the journal copy, for
	// server-originated notices (reminders, share invitations).
	DeliverNotice(userID, sessionEmail, from string, rcpts []string, raw []byte) (notReached []string, err error)
}

// SetInviteSender wires the delivery of iMIP invitations, updates and
// cancellations from the web UI. nil (the default) sends nothing.
func (h *CalendarHandler) SetInviteSender(s inviteSender) { h.invites = s }

// SetAddressStore wires the send-as check that decides whether the acting user
// may send as an event's organiser. nil permits only the session address.
func (h *CalendarHandler) SetAddressStore(as *store.AddressStore) {
	h.addresses = as
	h.owned = nil
	if as != nil {
		h.owned = as
	}
}

// InviteSender returns the wired invitation sender, or nil.
func (h *CalendarHandler) InviteSender() inviteSender { return h.invites }

// HasAddressStore reports whether the send-as store is wired.
func (h *CalendarHandler) HasAddressStore() bool { return h.addresses != nil }

// invitation is one iMIP message to send: a REQUEST or CANCEL about event to a
// set of recipients.
type invitation struct {
	method  string
	updated bool
	event   *bongov1.Event
	to      []string
	// recurrenceID makes the message about one instance of a series; uid, when
	// set, replaces the UID of the built event (an instance is built from its
	// structured fields, whose UID is the guid, while a CalDAV series keeps the
	// UID its client chose).
	recurrenceID string
	uid          string
}

// notifyAttendees sends the iMIP messages that follow a saved change to an
// event: before is the event as stored earlier (nil for a create) and after
// the event as saved (nil for a delete). It returns the addresses the messages
// did not reach.
//
// Sending is best-effort by design: the event is already saved, and a failure
// is reported to the user by name rather than undoing the save. Nothing is
// sent unless the acting user may send as the event's organiser, so an event
// organised by someone else (imported over CalDAV, say) is never answered in
// the organiser's name. Rate limits and quota apply to the acting user.
//
// A save that changes neither time, place, repeat rule nor attendees sends
// nothing, so it does not spend the recipient budget. Nor does a change whose
// every side lies entirely in the past (see changeEntirelyPast): a create, a delete
// or an edit of an event that has ended. An edit that moves a past event into
// the future, or a future one into the past, still sends, so attendees do not
// keep a stale entry.
func (h *CalendarHandler) notifyAttendees(r *http.Request, userID, email string, before, after *bongov1.Event) (notReached []string) {
	return h.deliverPlan(r, userID, email, h.planAttendees(userID, email, before, after, nil))
}

// planAttendees is the part of notifyAttendees that decides what to send,
// without sending it. CalDAV implicit scheduling plans with it too; addresses
// in skip (lower-cased) are sent nothing and take up none of the recipient
// limit.
func (h *CalendarHandler) planAttendees(userID, email string, before, after *bongov1.Event, skip map[string]bool) []invitation {
	if h.invites == nil || (before == nil && after == nil) {
		return nil
	}
	if h.changeEntirelyPast(userID, before, after) {
		return nil
	}
	ev := after
	if ev == nil {
		ev = before
	}
	organiser := ev.Organizer
	if !h.mayOrganiseAs(userID, email, organiser) {
		return nil
	}

	var plan []invitation
	switch {
	case before == nil:
		plan = append(plan, invitation{method: imip.MethodRequest, event: after, to: h.inviteRecipients(userID, email, organiser, after.Attendees, skip)})
	case after == nil:
		gone := proto.Clone(before).(*bongov1.Event)
		gone.Sequence = before.Sequence + 1
		plan = append(plan, invitation{method: imip.MethodCancel, event: gone, to: h.inviteRecipients(userID, email, organiser, before.Attendees, skip)})
	case inviteRelevantChange(before, after):
		plan = append(plan, invitation{method: imip.MethodRequest, updated: true, event: after, to: h.inviteRecipients(userID, email, organiser, after.Attendees, skip)})
		if removed := removedAttendees(before, after); len(removed) > 0 {
			gone := proto.Clone(before).(*bongov1.Event)
			gone.Attendees = removed
			// At least one above the REQUEST the attendee last saw.
			gone.Sequence = max(after.Sequence, before.Sequence+1)
			plan = append(plan, invitation{method: imip.MethodCancel, event: gone, to: h.inviteRecipients(userID, email, organiser, removed, skip)})
		}
	}
	return plan
}

// changeEntirelyPast reports whether every side of a change that exists is
// entirely past (store.EventEntirelyPast), by the handler's clock and the
// user's zone (which decides when an all-day event is over). A missing side
// counts as past, so a create or a delete is judged by the other.
func (h *CalendarHandler) changeEntirelyPast(userID string, before, after *bongov1.Event) bool {
	now, loc := h.clock(), h.userLocation(userID)
	past := func(e *bongov1.Event) bool { return e == nil || store.EventEntirelyPast(e, now, loc) }
	return past(before) && past(after)
}

// deliverPlan sends each invitation of plan that has recipients and returns
// the addresses that were not reached.
func (h *CalendarHandler) deliverPlan(r *http.Request, userID, email string, plan []invitation) (notReached []string) {
	_, notReached = h.deliverPlanIn(middleware.LocaleFromContext(r.Context()), userID, email, plan)
	return notReached
}

// deliverPlanIn is deliverPlan with the locale given, for callers that have
// no request: sent names every address a message was handed to and notReached
// those it did not reach.
func (h *CalendarHandler) deliverPlanIn(locale, userID, email string, plan []invitation) (sent, notReached []string) {
	loc := h.userLocation(userID)
	now := h.nowIn(userID)
	for _, inv := range plan {
		if len(inv.to) == 0 {
			continue
		}
		missed := h.sendInvitation(userID, email, locale, loc, now, inv)
		notReached = append(notReached, missed...)
		for _, a := range inv.to {
			if !slices.Contains(missed, a) {
				sent = append(sent, a)
			}
		}
	}
	return sent, notReached
}

// notifyInstance sends the iTIP messages that follow an instance edit or
// delete, with the guards of notifyAttendees. A "this event" change is about
// that instance alone (RECURRENCE-ID set); "this and following" changes the
// series: the original with its new UNTIL and, for an edit, the new series. A
// series with no attendees sends nothing.
func (h *CalendarHandler) notifyInstance(r *http.Request, userID, email string, c *InstanceChange) (notReached []string) {
	if c == nil || c.Before == nil {
		return nil
	}
	return h.deliverPlan(r, userID, email, h.planInstance(userID, email, c, nil))
}

// planInstance is the part of notifyInstance that decides what to send,
// without sending it. CalDAV implicit scheduling plans one occurrence with it
// too: a create has no Before (the organiser is then After's), and addresses
// in skip (lower-cased) are sent nothing and take up none of the recipient
// limit.
func (h *CalendarHandler) planInstance(userID, email string, c *InstanceChange, skip map[string]bool) []invitation {
	if h.invites == nil || c == nil || (c.Before == nil && c.After == nil) {
		return nil
	}
	series := c.Before
	if series == nil {
		series = c.After
	}
	organiser := series.Organizer
	if !h.mayOrganiseAs(userID, email, organiser) {
		return nil
	}
	to := func(e *bongov1.Event) []string {
		return h.inviteRecipients(userID, email, organiser, e.Attendees, skip)
	}
	// The occurrence as the attendees last saw it.
	original := func() (*bongov1.Event, bool) {
		if c.Original != nil {
			return proto.Clone(c.Original).(*bongov1.Event), true
		}
		if c.Before == nil {
			return nil, false
		}
		return store.FindOccurrence(c.Before, c.RecurrenceID)
	}

	var plan []invitation
	switch {
	case c.Scope == scopeThis && !c.Deleted:
		orig, _ := original()
		if c.Instance != nil && !h.changeEntirelyPast(userID, orig, c.Instance) {
			plan = append(plan, invitation{method: imip.MethodRequest, updated: true, event: c.Instance, to: to(c.Instance),
				recurrenceID: c.RecurrenceID, uid: seriesUID(c.After)})
		}
	case c.Scope == scopeThis:
		if inst, ok := original(); ok && !h.changeEntirelyPast(userID, inst, nil) {
			// At least one above the SEQUENCE the attendee last saw.
			inst.Sequence = max(c.After.Sequence, c.Before.Sequence+1, inst.Sequence+1)
			plan = append(plan, invitation{method: imip.MethodCancel, event: inst, to: to(inst),
				recurrenceID: c.RecurrenceID, uid: seriesUID(c.Before)})
		}
	case c.After == nil:
		// The first instance was chosen: the whole series is gone.
		if h.changeEntirelyPast(userID, c.Before, nil) {
			break
		}
		gone := proto.Clone(c.Before).(*bongov1.Event)
		gone.Sequence = c.Before.Sequence + 1
		plan = append(plan, invitation{method: imip.MethodCancel, event: gone, to: to(gone)})
		if c.NewSeries != nil {
			// The original was replaced by a new series, not just removed.
			plan = append(plan, invitation{method: imip.MethodRequest, event: c.NewSeries, to: to(c.NewSeries)})
		}
	default:
		if !h.changeEntirelyPast(userID, c.Before, c.After) {
			plan = append(plan, invitation{method: imip.MethodRequest, updated: true, event: c.After, to: to(c.After)})
		}
		if c.NewSeries != nil && !h.changeEntirelyPast(userID, nil, c.NewSeries) {
			plan = append(plan, invitation{method: imip.MethodRequest, event: c.NewSeries, to: to(c.NewSeries)})
		}
	}
	return plan
}

// seriesUID is the UID a series is known by outside: the one in its stored
// iCalendar object, or its guid.
func seriesUID(e *bongov1.Event) string {
	if e == nil {
		return ""
	}
	if len(e.IcalRaw) > 0 {
		if s, err := decodeSeries(e); err == nil {
			if p := s.master.Props.Get(ical.PropUID); p != nil && p.Value != "" {
				return p.Value
			}
		}
	}
	return e.Guid
}

// sendInvitation builds and delivers one message. A message that cannot be
// built or delivered at all reports every recipient as not reached.
func (h *CalendarHandler) sendInvitation(userID, email, locale string, loc *time.Location, now time.Time, inv invitation) []string {
	// The plan was checked for one version of the event; a message can be about
	// another (the stored copy, one occurrence) that names another organiser.
	organiser := inv.event.Organizer
	if !h.mayOrganiseAs(userID, email, organiser) {
		slog.Warn("calendar: invitation not sent, the user does not organise this version of the event", "user", userID, "guid", inv.event.Guid, "method", inv.method)
		return inv.to
	}
	cal, err := imip.BuildCalendar(inv.method, inv.event, inv.recurrenceID, now)
	if err != nil {
		slog.Warn("calendar: building invitation failed", "user", userID, "guid", inv.event.Guid, "method", inv.method, "error", err)
		return inv.to
	}
	if inv.uid != "" {
		if ve, _ := icalevent.Master(cal); ve != nil {
			ve.Props.SetText(ical.PropUID, inv.uid)
		}
	}
	subject, body := imip.Describe(inv.method, inv.updated, inv.event, loc, func(id string) string { return i18n.T(locale, id) })
	raw, err := imip.BuildMessage(imip.Params{
		Method: inv.method, From: organiser, To: inv.to, Subject: subject, TextBody: body, Cal: cal, Date: now,
	})
	if err != nil {
		slog.Warn("calendar: building invitation message failed", "user", userID, "guid", inv.event.Guid, "method", inv.method, "error", err)
		return inv.to
	}
	missed, err := h.invites.DeliverGenerated(userID, email, organiser, inv.to, raw)
	if err != nil {
		slog.Warn("calendar: sending invitations failed", "user", userID, "guid", inv.event.Guid, "method", inv.method,
			"recipients", len(inv.to), "not_reached", len(missed), "error", err)
		if len(missed) == 0 {
			// A failure that names nobody must not look like success.
			return inv.to
		}
	}
	return missed
}

// mayOrganiseAs reports whether the acting user may write to attendees as the
// organiser addr. Only the user's own addresses count. Bongo never makes the
// address of a shared inbox an organiser, so an event that names one came from
// a received invitation, whose attendees and text its sender chose.
func (h *CalendarHandler) mayOrganiseAs(userID, email, addr string) bool {
	if !icalevent.ValidAddress(addr) {
		return false
	}
	ok, err := store.CanSendAsOwn(h.addresses, userID, email, addr)
	if err != nil {
		slog.Warn("calendar: send-as lookup failed, sending no invitations", "user", userID, "error", err)
	}
	return ok && err == nil
}

// maySendAs reports whether the acting user may send as addr, shared inboxes
// they are a member of included (store.CanSendAs).
func (h *CalendarHandler) maySendAs(userID, email, addr string) bool {
	ok, err := h.sendAsCheck(userID, email, addr)
	return ok && err == nil
}

// sendAsCheck is maySendAs that also reports a failed lookup, for a caller
// that must tell "may not" from "could not find out". ok is false on error.
func (h *CalendarHandler) sendAsCheck(userID, email, addr string) (bool, error) {
	ok, err := store.CanSendAs(h.addresses, userID, email, addr)
	if err != nil {
		slog.Warn("calendar: send-as lookup failed, sending no invitations", "user", userID, "error", err)
		return false, err
	}
	return ok, nil
}

// inviteRecipients returns the addresses to write to: valid, once each, and
// not the organiser or any other address the user sends as. A stored attendee
// list can come from a CalDAV client, so each address is validated again.
// Addresses in skip are left out before the limit is counted, so attendees a
// client schedules for itself do not take a recipient's place.
func (h *CalendarHandler) inviteRecipients(userID, email, organiser string, attendees []*bongov1.Attendee, skip map[string]bool) []string {
	seen := map[string]bool{strings.ToLower(organiser): true, strings.ToLower(email): true}
	for a := range skip {
		seen[strings.ToLower(a)] = true
	}
	var out []string
	for _, a := range attendees {
		if len(out) >= icalevent.MaxAttendees {
			break
		}
		key := strings.ToLower(a.Address)
		if seen[key] || !icalevent.ValidAddress(a.Address) {
			continue
		}
		seen[key] = true
		if own, err := store.CanSendAsOwn(h.addresses, userID, email, a.Address); err == nil && own {
			continue
		}
		out = append(out, a.Address)
	}
	return out
}

// inviteRelevantChange reports whether an edit changes what an invitation
// tells: when, where, how often, who, or the title and description.
func inviteRelevantChange(before, after *bongov1.Event) bool {
	return icalevent.InviteRelevantChange(before, after)
}

// removedAttendees returns the attendees of before that after no longer has.
func removedAttendees(before, after *bongov1.Event) []*bongov1.Attendee {
	still := make(map[string]bool, len(after.Attendees))
	for _, a := range after.Attendees {
		still[strings.ToLower(a.Address)] = true
	}
	var out []*bongov1.Attendee
	for _, a := range before.Attendees {
		if !still[strings.ToLower(a.Address)] {
			out = append(out, a)
		}
	}
	return out
}

// The not-reached warning travels in the redirect as the first few addresses
// plus a count, so a 100-attendee failure does not make a 3 kB URL. Only
// addresses that pass icalevent.ValidAddress are shown, which limits what a
// crafted link can make the page say.
const (
	maxWarnAddresses = 5
	maxWarnMore      = 1000
	warnAddrParam    = "nr"
	warnMoreParam    = "nrmore"
)

// inviteWarningParams encodes the not-reached list as query parameters, or ""
// when everyone was reached.
func inviteWarningParams(notReached []string) string {
	if len(notReached) == 0 {
		return ""
	}
	shown := notReached
	if len(shown) > maxWarnAddresses {
		shown = shown[:maxWarnAddresses]
	}
	return encodeInviteWarning(shown, len(notReached)-len(shown))
}

func encodeInviteWarning(shown []string, more int) string {
	v := url.Values{warnAddrParam: {strings.Join(shown, ",")}}
	if more > 0 {
		v.Set(warnMoreParam, strconv.Itoa(more))
	}
	return v.Encode()
}

// withInviteWarning appends the warning parameters for notReached to path.
func withInviteWarning(path string, notReached []string) string {
	return appendParams(path, inviteWarningParams(notReached))
}

func appendParams(path, params string) string {
	switch {
	case params == "":
		return path
	case strings.Contains(path, "?"):
		return path + "&" + params
	default:
		return path + "?" + params
	}
}

// parseInviteWarning reads the warning parameters of a request, keeping only
// valid addresses.
func parseInviteWarning(q url.Values) (shown []string, more int) {
	for _, a := range strings.Split(q.Get(warnAddrParam), ",") {
		if icalevent.ValidAddress(a) && len(shown) < maxWarnAddresses {
			shown = append(shown, a)
		}
	}
	if len(shown) == 0 {
		return nil, 0
	}
	if n, err := strconv.Atoi(q.Get(warnMoreParam)); err == nil && n > 0 {
		more = min(n, maxWarnMore)
	}
	return shown, more
}

// inviteWarningText is the translated warning for a request that carries one,
// or "".
func inviteWarningText(r *http.Request) string {
	shown, more := parseInviteWarning(r.URL.Query())
	if len(shown) == 0 {
		return ""
	}
	locale := middleware.LocaleFromContext(r.Context())
	names := strings.Join(shown, ", ")
	if more > 0 {
		names = fmt.Sprintf(i18n.T(locale, "calendar.invitesNotReachedMore"), names, more)
	}
	return fmt.Sprintf(i18n.T(locale, "calendar.invitesNotReached"), names)
}
