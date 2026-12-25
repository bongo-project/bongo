package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	netmail "net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-ical"
	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/bongo-project/bongo/internal/auth"
	"github.com/bongo-project/bongo/internal/authlimit"
	"github.com/bongo-project/bongo/internal/davlimit"
	"github.com/bongo-project/bongo/internal/i18n"
	"github.com/bongo-project/bongo/internal/icalevent"
	"github.com/bongo-project/bongo/internal/store"
	"github.com/bongo-project/bongo/internal/web/middleware"
	"github.com/bongo-project/bongo/internal/web/templates"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Published calendar feeds.
//
// GET /pub/calendar/{owner}/{calendar}/{token}.ics is the one unauthenticated
// data route. The token is a capability stored on the Calendar record: 32
// random bytes, base64url in the link, independent of the session secret. It
// is never logged: no handler here logs r.URL or the token, and no error path
// passes either to slog.
//
// Every failure before the token has been validated answers one identical
// 404, so an unknown owner, an unknown or unpublished calendar, a malformed
// token, a wrong token and another calendar's token cannot be told apart. The
// password check (401, 429, 503) happens only after the token validates, and the
// event scan only after the password.

const (
	publishTokenBytes = 32
	publishDetailFull = "full"
	publishDetailBusy = "busy"
	// publishMaxAge is the Cache-Control max-age of a feed response, seconds.
	publishMaxAge = 300
	// publishMaxFailures wrong passwords within publishFailWindow lock a key
	// (the client IP, and the calendar as a whole) out with 429. The
	// per-calendar key is a deliberate denial-of-service lever for anyone who
	// holds the link but not the password: the throttle the requirement asks
	// for costs the legitimate subscribers their feed for the window.
	publishMaxFailures = 10
	publishFailWindow  = 15 * time.Minute
	// Bounds for a feed password. 72 is bcrypt's input limit.
	publishPasswordMin = 8
	publishPasswordMax = 72
)

// dummyToken is compared against when the calendar does not exist, so the
// miss costs the same comparison as a hit.
var dummyToken = make([]byte, publishTokenBytes)

// CalendarPublishHandler serves published calendar feeds.
type CalendarPublishHandler struct {
	events    *store.EventStore
	calendars *store.CalendarStore
	// limiter throttles wrong feed passwords per IP and per calendar. It is
	// its own instance: sharing the CalDAV one would let feed failures lock a
	// client out of CalDAV/CardDAV.
	limiter *authlimit.Limiter
	feeds   *feedCache
}

// NewCalendarPublishHandler creates the feed handler.
func NewCalendarPublishHandler(events *store.EventStore, calendars *store.CalendarStore) *CalendarPublishHandler {
	return &CalendarPublishHandler{
		events:    events,
		calendars: calendars,
		limiter:   authlimit.New(publishMaxFailures, publishFailWindow),
		feeds:     newFeedCache(feedTTL),
	}
}

// feedNotFound writes the one 404 every pre-authorisation failure shares.
func feedNotFound(w http.ResponseWriter) {
	http.Error(w, "not found", http.StatusNotFound)
}

// ServeFeed is the GET handler: the calendar as iCalendar.
func (h *CalendarPublishHandler) ServeFeed(w http.ResponseWriter, r *http.Request) {
	owner := chi.URLParam(r, "owner")
	guid := chi.URLParam(r, "calendar")

	// A bad encoding or length still falls through to the same lookup and
	// comparison, so every failure path does the same work.
	token, decErr := base64.RawURLEncoding.DecodeString(chi.URLParam(r, "token"))
	wellFormed := decErr == nil && len(token) == publishTokenBytes
	if !wellFormed {
		token = dummyToken
	}

	var cal *bongov1.Calendar
	if validOwnerID(owner) && validOwnerID(guid) {
		cal, _ = h.calendars.Get(owner, guid)
	}
	stored := dummyToken
	live := cal != nil && cal.Published && len(cal.PublishToken) == publishTokenBytes
	if live {
		stored = cal.PublishToken
	}
	if subtle.ConstantTimeCompare(token, stored) != 1 || !wellFormed || !live {
		feedNotFound(w)
		return
	}

	if cal.PublishPasswordHash != "" && !h.authorise(w, r, owner, guid, cal.PublishPasswordHash) {
		return
	}

	busy := cal.PublishDetail == publishDetailBusy
	feed, err := h.feeds.get(r.Context(), feedKey{owner, guid, busy}, func(ctx context.Context) (*builtFeed, error) {
		return h.buildFeed(ctx, owner, guid, busy)
	})
	switch {
	case errors.Is(err, errFeedBusy), errors.Is(err, errFeedTooLarge):
		slog.Warn("calendar feed: not served", "owner", owner, "calendar", guid, "error", err)
		w.Header().Set("Retry-After", strconv.Itoa(publishMaxAge))
		http.Error(w, "the calendar cannot be served now", http.StatusServiceUnavailable)
		return
	case err != nil:
		slog.Error("calendar feed: building failed", "owner", owner, "calendar", guid, "error", err)
		http.Error(w, "failed to build the calendar", http.StatusInternalServerError)
		return
	}

	hdr := w.Header()
	hdr.Set("ETag", feed.etag)
	hdr.Set("Cache-Control", fmt.Sprintf("private, max-age=%d", publishMaxAge))
	if etagMatches(r.Header.Get("If-None-Match"), feed.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	hdr.Set("Content-Type", "text/calendar; charset=utf-8")
	_, _ = w.Write(feed.body)
}

// buildFeed encodes the published calendar. It holds only the events of that
// calendar, and gives up when they are more than one feed may hold.
func (h *CalendarPublishHandler) buildFeed(ctx context.Context, owner, guid string, busy bool) (*builtFeed, error) {
	var inCal []*bongov1.Event
	var cost int64
	err := h.events.Each(ctx, owner, func(e *bongov1.Event) error {
		if !eventInCalendar(e, guid) {
			return nil
		}
		// 1 KiB stands for the fields beside the stored object.
		if cost += 1024 + davlimit.Cost(e.IcalRaw); cost > maxFeedCost {
			return errFeedTooLarge
		}
		inCal = append(inCal, e)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing events: %w", err)
	}

	feed := buildCalendarICS(inCal, publishTransform(busy), func(e *bongov1.Event) time.Time {
		return time.Unix(max(e.UpdatedAt, e.CreatedAt), 0)
	})
	var buf bytes.Buffer
	if len(feed.Children) == 0 {
		// The encoder refuses a calendar with no components, but an empty
		// published calendar is a valid feed.
		buf.WriteString("BEGIN:VCALENDAR\r\nPRODID:-//Bongo//Calendar//EN\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n")
	} else if err := ical.NewEncoder(&buf).Encode(feed); err != nil {
		return nil, fmt.Errorf("encoding calendar: %w", err)
	}

	// The ETag is a hash of the body only; it must never be derived from the
	// token.
	sum := sha256.Sum256(buf.Bytes())
	return &builtFeed{body: bytes.Clone(buf.Bytes()), etag: `"` + hex.EncodeToString(sum[:16]) + `"`}, nil
}

// authorise enforces the feed password on a request whose token is valid. It
// writes the 401 or 429 itself and reports whether to continue.
//
// Any user name is accepted. A request without credentials is a plain
// challenge, not a guess: it costs no bcrypt and is not counted, otherwise a
// client that always probes before sending credentials would lock itself out.
func (h *CalendarPublishHandler) authorise(w http.ResponseWriter, r *http.Request, owner, guid, hash string) bool {
	ipKey := middleware.ClientIP(r)
	calKey := "pubcal\x00" + owner + "\x00" + guid
	// Checked before bcrypt runs so a locked-out source costs nothing.
	blocked := func() {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(publishFailWindow.Seconds())))
		http.Error(w, "too many attempts", http.StatusTooManyRequests)
	}
	if h.limiter.Blocked(ipKey) || h.limiter.Blocked(calKey) {
		blocked()
		return false
	}
	if _, pw, ok := r.BasicAuth(); ok {
		release, err := h.limiter.Reserve(ipKey, calKey)
		if errors.Is(err, authlimit.ErrBlocked) {
			blocked()
			return false
		}
		if err == nil {
			defer release()
			err = auth.ComparePassword([]byte(hash), []byte(pw))
		}
		switch {
		case err == nil:
			return true
		case errors.Is(err, authlimit.ErrBusy), errors.Is(err, auth.ErrBusy):
			// Not judged, so not counted.
			w.Header().Set("Retry-After", "5")
			http.Error(w, "server busy, try again later", http.StatusServiceUnavailable)
			return false
		}
		h.limiter.Record(ipKey)
		h.limiter.Record(calKey)
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="calendar", charset="UTF-8"`)
	http.Error(w, "authentication required", http.StatusUnauthorized)
	return false
}

// etagMatches reports whether an If-None-Match header lists etag (or *).
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if part == "*" || part == etag {
			return true
		}
	}
	return false
}

// eventInCalendar reports whether e belongs to calendar guid; an event with
// no calendar belongs to the default one, whose guid is "default".
func eventInCalendar(e *bongov1.Event, guid string) bool {
	if e.CalendarId == "" {
		return guid == "default"
	}
	return e.CalendarId == guid
}

// busyKept is the allow-list of properties a busy-form VEVENT keeps: its
// identity and its time structure. RRULE, RDATE, EXDATE and RECURRENCE-ID are
// kept alongside DTSTART and DTEND because without them a recurring series
// would show only its first instance. Everything else, including every X-
// property, is dropped.
var busyKept = map[string]bool{
	ical.PropUID:             true,
	ical.PropDateTimeStamp:   true,
	ical.PropDateTimeStart:   true,
	ical.PropDateTimeEnd:     true,
	ical.PropDuration:        true,
	ical.PropRecurrenceRule:  true,
	ical.PropRecurrenceDates: true,
	ical.PropExceptionDates:  true,
	ical.PropRecurrenceID:    true,
}

// publishTransform returns the per-object transform of a feed: it sees every
// VEVENT of one stored object, so an override can be judged against its
// master. Both modes drop ATTENDEE, ORGANIZER and every sub-component (VALARM).
// A private event (CLASS PRIVATE or CONFIDENTIAL, read from the raw VEVENT: the
// Event proto has no class field) is reduced to the busy form even in full
// mode, and so is every override of a private master, whatever its own CLASS.
// An object whose raw iCalendar did not decode is reduced too, because its
// VEVENT is synthesised from the proto and its class is unknown.
//
// A reduced VEVENT that is transparent or cancelled is left out, and an
// override left out adds an EXDATE to its kept master, so the master's rule
// does not produce that occurrence as busy.
func publishTransform(busy bool) func([]*ical.Component, bool) []*ical.Component {
	return func(vevents []*ical.Component, undecodable bool) []*ical.Component {
		var master *ical.Component
		for _, c := range vevents {
			if c.Props.Get(ical.PropRecurrenceID) == nil {
				master = c
				break
			}
		}
		masterPrivate := master != nil && isPrivateClass(master)

		var out, dropped []*ical.Component
		keptMaster := false
		for _, c := range vevents {
			isOverride := c.Props.Get(ical.PropRecurrenceID) != nil
			reduce := busy || undecodable || isPrivateClass(c) || (isOverride && masterPrivate)
			if reduce && isHidden(c) {
				if isOverride {
					dropped = append(dropped, c)
				}
				continue
			}
			delete(c.Props, ical.PropAttendee)
			delete(c.Props, ical.PropOrganizer)
			c.Children = nil
			if reduce {
				for name := range c.Props {
					if !busyKept[strings.ToUpper(name)] {
						delete(c.Props, name)
					}
				}
				c.Props.SetText(ical.PropSummary, "Busy")
			}
			if c == master {
				keptMaster = true
			}
			out = append(out, c)
		}
		if keptMaster {
			for _, o := range dropped {
				if ex := exdateFor(master, o.Props.Get(ical.PropRecurrenceID)); ex != nil {
					master.Props.Add(ex)
				}
			}
		}
		return out
	}
}

// isPrivateClass reports whether c says CLASS:PRIVATE or CONFIDENTIAL.
func isPrivateClass(c *ical.Component) bool {
	class, _ := c.Props.Text(ical.PropClass)
	class = strings.ToUpper(class)
	return class == "PRIVATE" || class == "CONFIDENTIAL"
}

// isHidden reports whether c is transparent or cancelled, so it occupies no
// time in a feed.
func isHidden(c *ical.Component) bool {
	if v, _ := c.Props.Text(ical.PropTransparency); strings.EqualFold(v, "TRANSPARENT") {
		return true
	}
	v, _ := c.Props.Text(ical.PropStatus)
	return strings.EqualFold(v, "CANCELLED")
}

// exdateFor builds a fresh EXDATE for the occurrence a RECURRENCE-ID names.
// Only the value and its VALUE and TZID parameters are copied (never RANGE or
// an X- parameter), so nothing else of the override reaches the feed. A UTC
// value against a zoned master is rewritten in the master's zone, because
// some clients compare the strings.
func exdateFor(master *ical.Component, rid *ical.Prop) *ical.Prop {
	if rid == nil || rid.Value == "" {
		return nil
	}
	ex := ical.NewProp(ical.PropExceptionDates)
	ex.Value = rid.Value
	for _, k := range []string{ical.ParamValue, "TZID"} {
		if v := rid.Params.Get(k); v != "" {
			ex.Params.Set(k, v)
		}
	}
	if start := master.Props.Get(ical.PropDateTimeStart); start != nil && strings.HasSuffix(rid.Value, "Z") && rid.Params.Get("TZID") == "" {
		if tzid := start.Params.Get("TZID"); tzid != "" {
			if loc, ok := icalevent.Zone(tzid); ok {
				if t, err := time.Parse("20060102T150405Z", rid.Value); err == nil {
					ex.Value = t.In(loc).Format("20060102T150405")
					ex.Params.Set("TZID", tzid)
				}
			}
		}
	}
	return ex
}

// newPublishToken returns 32 bytes from crypto/rand.
func newPublishToken() ([]byte, error) {
	t := make([]byte, publishTokenBytes)
	if _, err := rand.Read(t); err != nil {
		return nil, fmt.Errorf("generating publish token: %w", err)
	}
	return t, nil
}

// PublishLinks returns the https:// and webcal:// links of a published
// calendar for host. The token is the capability, so callers show it only to
// the owner.
func PublishLinks(host, owner, guid string, token []byte) (httpsLink, webcalLink string) {
	path := "//" + host + "/pub/calendar/" + url.PathEscape(owner) + "/" + url.PathEscape(guid) + "/" +
		base64.RawURLEncoding.EncodeToString(token) + ".ics"
	return "https:" + path, "webcal:" + path
}

// publishSettings builds the settings-card data for one calendar.
func publishSettings(host, owner string, c *bongov1.Calendar) templates.PublishSettings {
	p := templates.PublishSettings{
		Calendar:    c.Guid,
		Published:   c.Published && len(c.PublishToken) == publishTokenBytes,
		Busy:        c.PublishDetail == publishDetailBusy,
		HasPassword: c.PublishPasswordHash != "",
	}
	if p.Published {
		p.HTTPSLink, p.WebcalLink = PublishLinks(host, owner, c.Guid, c.PublishToken)
	}
	return p
}

// publishDone ends a successful settings mutation.
func publishDone(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("HX-Trigger", "calendarRefresh")
	refreshSettings(w, r)
	w.WriteHeader(http.StatusOK)
}

// publishMutation looks the calendar up as its owner (a grantee gets 404),
// then applies fn through the calendar lock. All four mutation routes share
// it.
func (h *CalendarHandler) publishMutation(w http.ResponseWriter, r *http.Request, fn func(*bongov1.Calendar) error) {
	userID, _ := middleware.UserFromContext(r.Context())
	calID := chi.URLParam(r, "calendarID")
	if _, err := h.calendars.Get(userID, calID); err != nil {
		http.Error(w, "calendar not found", http.StatusNotFound)
		return
	}
	if err := h.calendars.Mutate(userID, calID, fn); err != nil {
		slog.Error("calendar: publish update failed", "user", userID, "calendar", calID, "error", err)
		http.Error(w, "failed to update calendar", http.StatusInternalServerError)
		return
	}
	publishDone(w, r)
}

// PublishCalendar handles POST: publish with a detail level, generating a
// token when there is none. Repeating it changes only the detail.
func (h *CalendarHandler) PublishCalendar(w http.ResponseWriter, r *http.Request) {
	detail := r.FormValue("detail")
	if detail == "" {
		detail = publishDetailFull
	}
	if detail != publishDetailFull && detail != publishDetailBusy {
		http.Error(w, "invalid detail", http.StatusBadRequest)
		return
	}
	h.publishMutation(w, r, func(c *bongov1.Calendar) error {
		if len(c.PublishToken) != publishTokenBytes {
			t, err := newPublishToken()
			if err != nil {
				return err
			}
			c.PublishToken = t
		}
		c.Published = true
		c.PublishDetail = detail
		return nil
	})
}

// RegeneratePublish handles POST: a new token; the old link answers 404 at
// once on this node. A calendar that is not published is refused.
func (h *CalendarHandler) RegeneratePublish(w http.ResponseWriter, r *http.Request) {
	userID, _ := middleware.UserFromContext(r.Context())
	cal, err := h.calendars.Get(userID, chi.URLParam(r, "calendarID"))
	if err != nil {
		http.Error(w, "calendar not found", http.StatusNotFound)
		return
	}
	if !cal.Published {
		http.Error(w, "calendar is not published", http.StatusConflict)
		return
	}
	h.publishMutation(w, r, func(c *bongov1.Calendar) error {
		if !c.Published {
			return fmt.Errorf("calendar was unpublished meanwhile")
		}
		t, err := newPublishToken()
		if err != nil {
			return err
		}
		c.PublishToken = t
		return nil
	})
}

// UnpublishCalendar handles POST: stop publishing, clear the token and the
// feed password.
func (h *CalendarHandler) UnpublishCalendar(w http.ResponseWriter, r *http.Request) {
	h.publishMutation(w, r, func(c *bongov1.Calendar) error {
		c.Published = false
		c.PublishToken = nil
		c.PublishPasswordHash = ""
		return nil
	})
}

// SetPublishPassword handles POST: set the feed password, or remove it with
// remove_password=1. An empty password without it changes nothing.
func (h *CalendarHandler) SetPublishPassword(w http.ResponseWriter, r *http.Request) {
	remove := r.FormValue("remove_password") != ""
	pw := r.FormValue("password")
	var hash string
	switch {
	case remove:
	case pw == "":
		userID, _ := middleware.UserFromContext(r.Context())
		if _, err := h.calendars.Get(userID, chi.URLParam(r, "calendarID")); err != nil {
			http.Error(w, "calendar not found", http.StatusNotFound)
			return
		}
		publishDone(w, r)
		return
	default:
		if len(pw) < publishPasswordMin || len(pw) > publishPasswordMax {
			http.Error(w, "password must be 8 to 72 bytes", http.StatusBadRequest)
			return
		}
		b, err := bcrypt.GenerateFromPassword([]byte(pw), auth.PasswordHashCost)
		if err != nil {
			http.Error(w, "failed to update calendar", http.StatusInternalServerError)
			return
		}
		hash = string(b)
	}
	h.publishMutation(w, r, func(c *bongov1.Calendar) error {
		c.PublishPasswordHash = hash
		return nil
	})
}

// SendPublicLink handles POST: email the public feed link of a published
// calendar to an address the owner types. It is an ordinary message from the
// owner's session address, not a grant, so it neither needs nor creates an
// account on the other side.
//
// The link is the feed capability, so it is built on the configured host
// (linkHost), never the request's, and neither it nor the address is logged.
// The share limiter is charged first and DeliverGenerated applies the send
// limits for external recipients on top. It is mail the owner sends to an
// address they typed, so it is journaled like any other sent message, and a
// journal failure fails the send.
func (h *CalendarHandler) SendPublicLink(w http.ResponseWriter, r *http.Request) {
	userID, ownerEmail := middleware.UserFromContext(r.Context())
	calID := chi.URLParam(r, "calendarID")
	locale := middleware.LocaleFromContext(r.Context())
	// fail answers with a translated message: the form shows the body.
	fail := func(status int, key string) { http.Error(w, i18n.T(locale, key), status) }

	if h.shareLimiter != nil && !h.shareLimiter.Allow(userID) {
		secs := max(int(math.Ceil(h.shareLimiter.RetryAfter(userID).Seconds())), 1)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		fail(http.StatusTooManyRequests, "calendar.publicLinkTooMany")
		return
	}
	cal, err := h.calendars.Get(userID, calID)
	if err != nil {
		fail(http.StatusNotFound, "calendar.publicLinkNotFound")
		return
	}
	if !cal.Published || len(cal.PublishToken) != publishTokenBytes {
		fail(http.StatusConflict, "calendar.publicLinkNotPublished")
		return
	}
	parsed, err := netmail.ParseAddress(strings.TrimSpace(r.FormValue("send_to")))
	if err != nil || parsed.Name != "" || !validMailAddress(parsed.Address) {
		fail(http.StatusBadRequest, "calendar.publicLinkInvalidAddress")
		return
	}
	host := h.linkHost(r)
	if h.invites == nil || host == "" || !validMailAddress(ownerEmail) {
		fail(http.StatusServiceUnavailable, "calendar.publicLinkUnavailable")
		return
	}

	owner, name := inviteName(ownerEmail), inviteName(cal.Name)
	link := publishSettings(host, userID, cal).HTTPSLink
	subject := fmt.Sprintf(i18n.T(locale, "calendar.publicLinkSubject"), owner, name)
	body := fmt.Sprintf(i18n.T(locale, "calendar.publicLinkBody"), owner, name, link)
	raw, err := buildPlainMail(ownerEmail, parsed.Address, subject, body, time.Now())
	if err != nil {
		slog.Error("calendar: public link message failed", "user", userID, "calendar", calID, "error", err)
		fail(http.StatusInternalServerError, "calendar.publicLinkFailed")
		return
	}
	notReached, err := h.invites.DeliverGenerated(userID, ownerEmail, ownerEmail, []string{parsed.Address}, raw)
	if err != nil || len(notReached) > 0 {
		slog.Warn("calendar: public link not delivered", "user", userID, "calendar", calID, "error", err)
		fail(http.StatusBadGateway, "calendar.publicLinkNotDelivered")
		return
	}
	// Nothing on the page changes, so no refresh: the confirmation fragment
	// goes into the form's status area.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := templates.FlashMessage(i18n.T(locale, "calendar.publicLinkSent"), "success").Render(r.Context(), w); err != nil {
		slog.Warn("calendar: rendering the public link confirmation failed", "error", err)
	}
}
