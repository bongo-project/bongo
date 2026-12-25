package caldav

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/emersion/go-ical"
	webdav "github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/davlimit"
	"github.com/bongo-project/bongo/internal/icalevent"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Path hierarchy (after stripping /caldav prefix):
// /                                     -> root (depth 0)
// /{userID}/                            -> user principal (depth 1)
// /{userID}/calendars/                  -> calendar home set (depth 2)
// /{userID}/calendars/{calID}/          -> calendar (depth 3)
// /{userID}/calendars/{calID}/{guid}.ics -> calendar object (depth 4)

// Backend implements the caldav.Backend interface.
type Backend struct {
	events    *store.EventStore
	tasks     *store.TaskStore // nil: VTODO is not served
	calendars *store.CalendarStore
	logger    *slog.Logger

	// quota gates PUT. Nil means unlimited (dev, tests, edge). DELETE is never
	// gated so a user over quota can still free space.
	quota QuotaChecker

	// storage refuses PUT while the data volume is nearly full. Nil means
	// never refuse. DELETE and reads are not gated.
	storage StorageGate

	// grants authorises shared calendars. Nil means none are served.
	grants GrantReader

	// scheduler sends invitations and replies for a PUT or DELETE (RFC 6638
	// implicit scheduling). Nil means none are sent and the scheduling
	// collections are not served.
	scheduler Scheduler
	// inbox is the schedule inbox collection. Nil means it is empty.
	inbox ScheduleInbox

	// now is the clock of the entirely-past check; nil means time.Now.
	now func() time.Time
}

// StorageGate is satisfied by *diskspace.Monitor.
type StorageGate interface {
	Low() bool
}

// ErrStorageLow is wrapped into the 507 Insufficient Storage that a PUT
// returns while the server is short of disk space.
var ErrStorageLow = errors.New("insufficient system storage")

// SetStorageGate installs the free-space gate. Call before serving.
func (b *Backend) SetStorageGate(g StorageGate) { b.storage = g }

// QuotaChecker is satisfied by *store.DomainQuotaStore. PUT asks whether the
// stored record (create) or its growth (update) would push the owner's domain
// over quota, the same question the web handlers ask.
type QuotaChecker interface {
	RecipientWouldExceedQuota(userID string, addBytes int64) (bool, error)
}

// ErrStorageQuotaExceeded is wrapped into the 507 Insufficient Storage that a
// PUT returns when the object would not fit in the owner's domain quota.
var ErrStorageQuotaExceeded = errors.New("storage quota exceeded")

// SetQuotaChecker installs the storage-quota checker. Call before serving.
func (b *Backend) SetQuotaChecker(qc QuotaChecker) { b.quota = qc }

// checkQuota refuses a write that would not fit. addBytes is the stored record
// size for a create or the growth of the record for an update; a PUT that does
// not grow the record (addBytes <= 0) is always allowed, even at quota, because
// clients re-PUT the whole object on every edit and a user at quota must be
// able to shrink or fix it. This matches the web handlers. DELETE is never
// gated. The check is best effort: the usage figure is recomputed periodically
// (about ten minutes stale) and concurrent PUTs can overshoot, so it is not a
// hard limit. A checker error fails open, as on the web paths: a transient
// store error must not turn into data loss for a user's calendar or contacts.
func (b *Backend) checkQuota(userID string, addBytes int64) error {
	if b.quota == nil || addBytes <= 0 {
		return nil
	}
	exceeds, err := b.quota.RecipientWouldExceedQuota(userID, addBytes)
	if err != nil {
		b.logger.Warn("quota check error (fail open)", "user", userID, "error", err)
		return nil
	}
	if exceeds {
		return webdav.NewHTTPError(http.StatusInsufficientStorage, ErrStorageQuotaExceeded)
	}
	return nil
}

// NewBackend creates a CalDAV backend.
func NewBackend(events *store.EventStore, calendars *store.CalendarStore, logger *slog.Logger) *Backend {
	return &Backend{events: events, calendars: calendars, logger: logger}
}

type ctxKey string

const userIDCtxKey ctxKey = "caldav-user-id"

// WithUserID adds a userID to the context.
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userIDCtxKey, userID)
}

func getUserID(ctx context.Context) string {
	if v, ok := ctx.Value(userIDCtxKey).(string); ok {
		return v
	}
	return ""
}

func userPath(userID string) string {
	return "/caldav/" + userID + "/"
}

func homeSetPath(userID string) string {
	return "/caldav/" + userID + "/calendars/"
}

func calPath(userID, calID string) string {
	return "/caldav/" + userID + "/calendars/" + calID + "/"
}

func objectPath(userID, calID, guid string) string {
	return "/caldav/" + userID + "/calendars/" + calID + "/" + guid + ".ics"
}

// CurrentUserPrincipal returns the principal path for the current user.
func (b *Backend) CurrentUserPrincipal(ctx context.Context) (string, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return userPath(userID), nil
}

// CalendarHomeSetPath returns the calendar home set path.
func (b *Backend) CalendarHomeSetPath(ctx context.Context) (string, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return "", fmt.Errorf("no user in context")
	}
	return homeSetPath(userID), nil
}

// ListCalendars returns the user's calendars.
func (b *Backend) ListCalendars(ctx context.Context) ([]caldav.Calendar, error) {
	userID := getUserID(ctx)
	if userID == "" {
		return nil, fmt.Errorf("no user in context")
	}

	// Ensure default calendar exists.
	if _, err := b.calendars.EnsureDefault(userID); err != nil {
		return nil, fmt.Errorf("ensuring default calendar: %w", err)
	}

	cals, err := b.calendars.List(userID)
	if err != nil {
		return nil, fmt.Errorf("listing calendars: %w", err)
	}

	var result []caldav.Calendar
	for _, c := range cals {
		result = append(result, caldav.Calendar{
			Path:                  calPath(userID, c.Guid),
			Name:                  c.Name,
			Description:           c.Description,
			SupportedComponentSet: b.components(c),
			MaxResourceSize:       davlimit.MaxObjectBytes,
		})
	}

	// Calendars shared with the user at read or write level. The grant list is
	// read now, on every listing; a freebusy or pending grant is not in it.
	if b.grants != nil {
		held, err := b.grants.ListCalendarGrantsHeld(userID)
		if err != nil {
			return nil, fmt.Errorf("listing shared calendars: %w", err)
		}
		for _, g := range held {
			if !store.LevelSatisfies(g.Level, store.GrantLevelRead) || g.Owner == userID {
				continue
			}
			cal, err := b.calendars.Get(g.Owner, g.Calendar)
			if err != nil {
				continue
			}
			result = append(result, caldav.Calendar{
				Path:                  calPath(userID, sharedSegment(g.Owner, g.Calendar)),
				Name:                  b.sharedName(g.Owner, cal.Name),
				Description:           cal.Description,
				SupportedComponentSet: b.components(cal),
				MaxResourceSize:       davlimit.MaxObjectBytes,
			})
		}
	}
	return result, nil
}

// GetCalendar returns calendar metadata.
func (b *Backend) GetCalendar(ctx context.Context, path string) (*caldav.Calendar, error) {
	t, err := b.resolve(ctx, path, kindCollection)
	if err != nil {
		return nil, err
	}

	cal, err := b.calendars.Get(t.keyOwner, t.calendar)
	if err != nil {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("calendar not found: %w", err))
	}
	name := cal.Name
	if t.shared() {
		name = b.sharedName(t.owner, cal.Name)
	}

	return &caldav.Calendar{
		Path:                  calPath(t.user, t.calSeg),
		Name:                  name,
		Description:           cal.Description,
		SupportedComponentSet: b.components(cal),
		MaxResourceSize:       davlimit.MaxObjectBytes,
	}, nil
}

// GetCalendarObject returns a single event as a CalDAV calendar object.
func (b *Backend) GetCalendarObject(ctx context.Context, path string, req *caldav.CalendarCompRequest) (*caldav.CalendarObject, error) {
	t, err := b.resolve(ctx, path, kindObject)
	if err != nil {
		return nil, err
	}

	cal := b.calendarOf(t)
	if b.allowsTodo(cal) {
		if obj, found, err := b.getTask(ctx, t); err != nil || found {
			return obj, err
		}
		if !store.CalendarAllows(cal, store.ComponentEvent) {
			return nil, httpErr(http.StatusNotFound, "not found")
		}
	}

	event, err := b.events.Get(t.keyOwner, t.guid)
	if errors.Is(err, store.ErrEventNotFound) {
		return nil, httpErr(http.StatusNotFound, "not found")
	}
	if err != nil {
		return nil, fmt.Errorf("reading event: %w", err)
	}
	// A grant covers one calendar: an event the owner keeps in another
	// calendar is not reachable through this one, by guid or otherwise.
	if t.shared() && eventCalendar(event) != t.calendar {
		return nil, httpErr(http.StatusNotFound, "not found")
	}

	if err := davlimit.Charge(ctx, davlimit.Cost(event.IcalRaw)); err != nil {
		return nil, err
	}
	return eventToCalendarObject(t.user, t.calSeg, event)
}

// eventCalendar is the calendar an event belongs to; none means the default.
func eventCalendar(e *bongov1.Event) string {
	if e.CalendarId == "" {
		return "default"
	}
	return e.CalendarId
}

// ListCalendarObjects returns all events in a calendar.
func (b *Backend) ListCalendarObjects(ctx context.Context, path string, req *caldav.CalendarCompRequest) ([]caldav.CalendarObject, error) {
	t, err := b.resolve(ctx, path, kindCollection)
	if err != nil {
		return nil, err
	}

	return b.collect(ctx, t, nil)
}

// collect returns the objects of the collection t names that match query, or
// all of them for a nil query. It holds one stored record at a time, and an
// object keeps its data only when the answer carries it. Every object returned
// is charged to the request (internal/davlimit).
func (b *Backend) collect(ctx context.Context, t target, query *caldav.CalendarQuery) ([]caldav.CalendarObject, error) {
	wantData := davlimit.WantsData(ctx)
	decode := wantData || query != nil
	var match objectMatcher
	if query != nil {
		match = newObjectMatcher(query)
	}

	var objects []caldav.CalendarObject
	add := func(obj *caldav.CalendarObject, raw []byte, name string, inRange func(start, end time.Time) bool) error {
		if match != nil {
			ok, err := match(obj, name, inRange)
			if err != nil || !ok {
				return err
			}
		}
		var cost int64
		if wantData {
			cost = davlimit.Cost(raw)
		} else {
			obj.Data = nil
		}
		if err := davlimit.Charge(ctx, cost); err != nil {
			return err
		}
		objects = append(objects, *obj)
		return nil
	}

	// Only the components the calendar holds are listed: an event filed in a
	// VTODO calendar by the web UI is not a member of its collection.
	cal := b.calendarOf(t)
	if b.allowsTodo(cal) {
		err := b.tasks.Each(ctx, t.keyOwner, func(task *bongov1.Task) error {
			if task.CalendarId != t.calendar {
				return nil
			}
			obj, err := taskObject(t.user, t.calSeg, task, decode)
			if err != nil {
				return nil
			}
			return add(obj, task.IcalRaw, ical.CompToDo, func(start, end time.Time) bool {
				return todoObjectInRange(obj.Data, start, end)
			})
		})
		if err != nil {
			return nil, fmt.Errorf("listing tasks: %w", err)
		}
	}
	if !store.CalendarAllows(cal, store.ComponentEvent) {
		return objects, nil
	}
	err := b.events.Each(ctx, t.keyOwner, func(e *bongov1.Event) error {
		// Filter by calendar, an empty calendar ID meaning the default one.
		if eventCalendar(e) != t.calendar {
			return nil
		}
		obj, err := eventObject(t.user, t.calSeg, e, decode)
		if err != nil {
			return nil
		}
		return add(obj, e.IcalRaw, ical.CompEvent, func(start, end time.Time) bool {
			return store.OccursIn(e, start, end)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("listing events: %w", err)
	}
	return objects, nil
}

// QueryCalendarObjects handles search/filter queries.
func (b *Backend) QueryCalendarObjects(ctx context.Context, path string, query *caldav.CalendarQuery) ([]caldav.CalendarObject, error) {
	t, err := b.resolve(ctx, path, kindCollection)
	if err != nil {
		return nil, err
	}
	return b.collect(ctx, t, query)
}

// PutCalendarObject creates or updates an event from iCal data.
func (b *Backend) PutCalendarObject(ctx context.Context, path string, calendar *ical.Calendar, opts *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
	if b.storage != nil && b.storage.Low() {
		return nil, webdav.NewHTTPError(http.StatusInsufficientStorage, ErrStorageLow)
	}
	t, err := b.resolve(ctx, path, kindObject)
	if err != nil {
		return nil, err
	}
	if !t.canWrite() {
		return nil, httpErr(http.StatusForbidden, "this calendar is shared read-only")
	}
	// Data and quota belong to the owner of the calendar: for a shared
	// calendar that is not the authenticated user.
	userID, guid, calID := t.keyOwner, t.guid, t.calendar

	// Ensure the calendars exist, so a first PUT from a new user finds Tasks.
	if !t.shared() {
		if _, err := b.calendars.EnsureDefault(userID); err != nil {
			return nil, fmt.Errorf("ensuring default calendar: %w", err)
		}
		// No parent collection: 409 Conflict (RFC 4918 9.7.1). Checked before
		// the component switch so an event and a task get the same answer, and
		// for an update too, which would otherwise move the event into a
		// calendar that does not exist. Not atomic with the write below.
		ok, err := b.calendars.Exists(userID, calID)
		if err != nil {
			return nil, fmt.Errorf("checking calendar: %w", err)
		}
		if !ok {
			return nil, httpErr(http.StatusConflict, "calendar does not exist")
		}
	}

	// A PUT holds one kind of component, and the calendar it targets must
	// take that kind (RFC 4791 5.3.2.1). Without this a VTODO PUT was stored
	// as an event with no title at 1970-01-01.
	kinds := putComponents(calendar)
	if len(kinds) != 1 {
		return nil, preconditionRefusal(caldav.PreconditionValidCalendarObjectResource)
	}
	dest := b.calendarOf(t)
	switch kinds[0] {
	case ical.CompEvent:
		if !store.CalendarAllows(dest, store.ComponentEvent) {
			return nil, preconditionRefusal(caldav.PreconditionSupportedCalendarComponent)
		}
	case ical.CompToDo:
		if !b.allowsTodo(dest) {
			return nil, preconditionRefusal(caldav.PreconditionSupportedCalendarComponent)
		}
	default:
		return nil, preconditionRefusal(caldav.PreconditionSupportedCalendarComponent)
	}

	// Ensure required calendar properties for encoding.
	if calendar.Props.Get(ical.PropProductID) == nil {
		calendar.Props.SetText(ical.PropProductID, "-//Bongo//Calendar//EN")
	}

	// Encode iCal to raw bytes for round-trip fidelity.
	var rawBuf bytes.Buffer
	if err := ical.NewEncoder(&rawBuf).Encode(calendar); err != nil {
		return nil, fmt.Errorf("encoding ical: %w", err)
	}

	if kinds[0] == ical.CompToDo {
		return b.putTodo(t, calendar, rawBuf.Bytes(), opts)
	}

	// One href must map to one object: a guid held by a task is refused.
	if clash, err := b.guidIsTask(userID, guid); err != nil {
		return nil, err
	} else if clash {
		return nil, httpErr(http.StatusForbidden, "forbidden")
	}

	// Extract VEVENT fields.
	event, fallback := icalToEvent(calendar, guid, calID)
	if fallback {
		b.logger.Debug("caldav: no master VEVENT, using earliest override", "user", userID, "guid", guid)
	}
	event.IcalRaw = rawBuf.Bytes()

	// Check if event exists (update vs create).
	existing, _ := b.events.Get(userID, guid)
	if existing == nil && !store.ValidObjectName(guid) {
		return nil, httpErr(http.StatusBadRequest, errObjectName)
	}
	// Create with a set guid is an upsert. A PUT through a shared collection
	// must not overwrite an owner event kept in another calendar, so a guid
	// that exists elsewhere is refused. The answer is the same 403 as a read
	// share gives, so it does not confirm the guid exists.
	if t.shared() && existing != nil && eventCalendar(existing) != calID {
		return nil, httpErr(http.StatusForbidden, "forbidden")
	}
	// The same upsert reaches an event of a subscribed calendar through any
	// other collection of the owner: the stored calendar decides, not the path.
	if subscribed, err := b.inSubscription(userID, existing); err != nil {
		return nil, err
	} else if subscribed {
		return nil, httpErr(http.StatusForbidden, "this calendar is a read-only subscription")
	}

	// Honour the conditional headers before writing anything. go-webdav parses
	// If-Match/If-None-Match into opts; ignoring them made every concurrent
	// edit a silent last-write-wins, which is the failure mode these headers
	// exist to prevent.
	var want string
	if existing != nil {
		// The ETag the object is served with, from the same code, so a GET
		// and an If-Match cannot disagree.
		obj, err := eventToCalendarObject("", "", existing)
		if err != nil {
			return nil, fmt.Errorf("computing etag: %w", err)
		}
		want = obj.ETag
	}
	if err := checkPreconditions(opts, existing != nil, want); err != nil {
		return nil, err
	}

	// Decide the scheduling before anything is written: a PUT that would
	// schedule in a name the user may not send as is refused whole. Events of
	// a shared calendar are the owner's meetings and are only stored.
	if t.shared() && b.namesOwnerAsOrganiser(t, calendar, existing) {
		return nil, preconditionRefusal(preconditionValidOrganizer)
	}
	var plan schedulePlan
	if b.scheduler != nil && !t.shared() {
		if plan, err = b.planSchedule(userID, calendar, event, existing); err != nil {
			return nil, err
		}
		if plan.mode == scheduleModeOrganiser {
			if err := organiserRevision(calendar, event, existing); err != nil {
				return nil, err
			}
		}
	}

	// Size the write with the quantity the usage recompute counts: the stored
	// record. A create is the whole record; an update is its growth.
	var addBytes int64
	if existing != nil {
		event.CreatedAt = existing.CreatedAt
		event.UpdatedAt = time.Now().Unix()
		addBytes = int64(proto.Size(event) - proto.Size(existing))
	} else {
		addBytes = store.EventRecordSize(event)
	}
	if err := b.checkQuota(userID, addBytes); err != nil {
		return nil, err
	}

	if existing != nil {
		if err := b.events.Update(userID, guid, event); err != nil {
			return nil, fmt.Errorf("updating event: %w", err)
		}
		b.logger.Info("caldav: event updated", "user", userID, "calendar", calID, "guid", guid)
	} else {
		if _, err := b.events.Create(userID, event); err != nil {
			return nil, fmt.Errorf("creating event: %w", err)
		}
		b.logger.Info("caldav: event created", "user", userID, "calendar", calID, "guid", guid)
	}

	// The object is saved; now send what the change calls for. The object
	// returned, and so its ETag, is the one finally stored, which can differ
	// from the client's by the SCHEDULE-STATUS the server added.
	stored := event
	if plan.mode != 0 {
		stored = b.scheduleAfterSave(userID, plan, calendar, event, existing)
	}
	return eventToCalendarObject(t.user, t.calSeg, stored)
}

// DeleteCalendarObject removes an event.
func (b *Backend) DeleteCalendarObject(ctx context.Context, path string) error {
	t, err := b.resolve(ctx, path, kindObject)
	if err != nil {
		return err
	}
	if !t.canWrite() {
		return httpErr(http.StatusForbidden, "this calendar is shared read-only")
	}
	userID, guid := t.keyOwner, t.guid
	cal := b.calendarOf(t)
	if b.allowsTodo(cal) {
		if handled, err := b.deleteTask(t); err != nil || handled {
			return err
		}
		if !store.CalendarAllows(cal, store.ComponentEvent) {
			return httpErr(http.StatusNotFound, "not found")
		}
	}
	if t.shared() {
		// Delete only what the grant covers: an owner event in another
		// calendar answers as if it did not exist.
		existing, err := b.events.Get(userID, guid)
		if errors.Is(err, store.ErrEventNotFound) {
			return httpErr(http.StatusNotFound, "not found")
		}
		if err != nil {
			return fmt.Errorf("reading event: %w", err)
		}
		if eventCalendar(existing) != t.calendar {
			return httpErr(http.StatusNotFound, "not found")
		}
	}
	// An event of a subscribed calendar is not deletable through any
	// collection: the next refresh would only bring it back.
	// A read error other than not-found fails closed: the check cannot be made.
	if existing, err := b.events.Get(userID, guid); err == nil {
		if subscribed, err := b.inSubscription(userID, existing); err != nil {
			return err
		} else if subscribed {
			return httpErr(http.StatusForbidden, "this calendar is a read-only subscription")
		}
	} else if errors.Is(err, store.ErrEventNotFound) {
		// Nothing to delete: answer 404 rather than apply a DELETE of an absent key.
		return httpErr(http.StatusNotFound, "not found")
	} else {
		return fmt.Errorf("reading event: %w", err)
	}

	// An event the user organises is cancelled for its attendees once it is
	// gone. A shared calendar's events are the owner's and send nothing.
	// An invitation the user was sent is declined for the organiser, again
	// only on the user's own calendar, never in the owner's name.
	var organised *bongov1.Event
	if b.scheduler != nil && !t.shared() {
		if e, err := b.events.Get(userID, guid); err == nil {
			organised = e
		}
	}

	if err := b.events.Delete(userID, guid); err != nil {
		b.logger.Warn("caldav: delete event failed", "user", userID, "guid", guid, "error", err)
		return err
	}
	b.logger.Info("caldav: event deleted", "user", userID, "guid", guid)
	b.cancelAfterDelete(userID, organised)
	b.declineAfterDelete(userID, organised)
	return nil
}

// icalToEvent extracts the summary fields of the series master into an Event
// proto. fallback reports that the calendar held only overrides.
func icalToEvent(cal *ical.Calendar, guid, calendarID string) (event *bongov1.Event, fallback bool) {
	event, fallback = icalevent.ToEvent(cal)
	event.Guid = guid
	event.CalendarId = calendarID
	return event, fallback
}

// eventToCalendarObject converts an Event proto to a CalDAV CalendarObject.
func eventToCalendarObject(userID, calID string, e *bongov1.Event) (*caldav.CalendarObject, error) {
	return eventObject(userID, calID, e, true)
}

// eventObject is eventToCalendarObject. Without decode, an event with a stored
// object is described from its stored bytes, which the iCalendar encoder wrote,
// and Data is nil.
func eventObject(userID, calID string, e *bongov1.Event, decode bool) (*caldav.CalendarObject, error) {
	if !decode && len(e.IcalRaw) > 0 {
		modTime := e.UpdatedAt
		if modTime == 0 {
			modTime = e.CreatedAt
		}
		return storedObject(objectPath(userID, cmp.Or(calID, e.CalendarId), e.Guid), modTime, e.IcalRaw, e.UpdatedAt), nil
	}
	var cal *ical.Calendar

	// If we have raw iCal data, use it for round-trip fidelity.
	if len(e.IcalRaw) > 0 {
		dec := ical.NewDecoder(bytes.NewReader(e.IcalRaw))
		var err error
		cal, err = dec.Decode()
		if err != nil {
			cal = nil
		}
	}

	// modTime is the last change; it is also the DTSTAMP of a synthesised
	// object, so the encoding (and the ETag hashed from it) depends on the
	// event alone and not on when it is served.
	modTime := time.Unix(e.UpdatedAt, 0)
	if e.UpdatedAt == 0 {
		modTime = time.Unix(e.CreatedAt, 0)
	}

	// Otherwise, synthesise from proto fields.
	if cal == nil {
		cal = icalevent.SynthesiseAt(e, modTime)
	}

	// Encode to bytes to get content length.
	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, fmt.Errorf("encoding ical: %w", err)
	}

	if calID == "" {
		calID = e.CalendarId
	}

	// An event with no stored raw (created in the web) is hashed by the
	// encoding served. That covers only what CalDAV serves: a web change to a
	// field that is not synthesised (reminder minutes, colour) leaves the
	// served content, and so the ETag, as it was.
	etag := store.ContentETagValue(e.IcalRaw, e.UpdatedAt)
	if len(e.IcalRaw) == 0 {
		etag = store.ContentETagValue(buf.Bytes(), 0)
	}

	return &caldav.CalendarObject{
		Path:          objectPath(userID, calID, e.Guid),
		ModTime:       modTime,
		ContentLength: int64(buf.Len()),
		ETag:          etag,
		Data:          cal,
	}, nil
}

// storedObject describes an object from its stored bytes, without its data.
func storedObject(path string, modTime int64, raw []byte, updatedAt int64) *caldav.CalendarObject {
	return &caldav.CalendarObject{
		Path:          path,
		ModTime:       time.Unix(modTime, 0),
		ContentLength: int64(len(raw)),
		ETag:          store.ContentETagValue(raw, updatedAt),
	}
}

// ErrPreconditionFailed is the cause wrapped into every 412 this backend
// returns. go-webdav's HTTPError lives in its internal package, so its status
// code cannot be inspected from outside the library; wrapping a sentinel gives
// callers and tests something stable to match with errors.Is without depending
// on message text.
var ErrPreconditionFailed = errors.New("precondition failed")

// checkPreconditions enforces If-Match and If-None-Match for a PUT.
//
// If-None-Match: * means "create only" -- fail if the resource exists.
// If-Match: <etag> means "update only this version" -- fail if the resource is
// gone or has moved on. Both answer 412 so the client re-reads and retries
// rather than silently clobbering somebody else's edit.
//
// want is the bare ETag the object is served with.
//
// A malformed header value is treated as a failed precondition rather than
// ignored: a client that sent a condition it meant must never have the write
// applied unconditionally.
func checkPreconditions(opts *caldav.PutCalendarObjectOptions, exists bool, want string) error {
	if opts == nil {
		return nil
	}

	if opts.IfNoneMatch.IsSet() {
		if !opts.IfNoneMatch.IsWildcard() {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-None-Match supports only *", ErrPreconditionFailed))
		}
		if exists {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-None-Match: * but the object already exists", ErrPreconditionFailed))
		}
	}

	if opts.IfMatch.IsSet() {
		if !exists {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-Match on an object that does not exist", ErrPreconditionFailed))
		}
		ok, err := opts.IfMatch.MatchETag(want)
		if err != nil {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: malformed If-Match: %v", ErrPreconditionFailed, err))
		}
		if !ok {
			return webdav.NewHTTPError(http.StatusPreconditionFailed,
				fmt.Errorf("%w: If-Match does not match the current object", ErrPreconditionFailed))
		}
	}

	return nil
}
