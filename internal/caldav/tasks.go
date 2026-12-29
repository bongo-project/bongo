package caldav

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/emersion/go-ical"
	webdav "github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"

	"github.com/bongo-project/bongo/internal/davlimit"
	"github.com/bongo-project/bongo/internal/icalevent"
	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// SetTaskStore enables tasks (VTODO). Without it no calendar reports or
// accepts VTODO, so a node without a task store never stores a task as
// something else.
func (b *Backend) SetTaskStore(ts *store.TaskStore) { b.tasks = ts }

// preconditionMaxInstances names the refusal of a series that costs too much to
// expand (RFC 4791 section 5.3.2.1).
const preconditionMaxInstances caldav.PreconditionType = "max-instances"

// saveError is the answer to a failed write of an object: a 403 when the store
// refused its recurrence rule, else err as what.
func saveError(what string, err error) error {
	if errors.Is(err, store.ErrRecurrenceCost) {
		return preconditionRefusal(preconditionMaxInstances)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// preconditionRefusal is a 403 carrying a CALDAV precondition element. The
// library's NewPreconditionError hard-codes 409, so its error is unwrapped and
// re-wrapped with the status RFC 4791 5.3.2.1 gives these preconditions;
// go-webdav renders the XML body from the inner error.
func preconditionRefusal(p caldav.PreconditionType) error {
	return webdav.NewHTTPError(http.StatusForbidden, errors.Unwrap(caldav.NewPreconditionError(p)))
}

// putComponents lists the distinct component names at the top level of a PUT,
// other than VTIMEZONE, which travels with whatever uses it.
func putComponents(cal *ical.Calendar) []string {
	var kinds []string
	for _, c := range cal.Children {
		if c.Name == ical.CompTimezone {
			continue
		}
		seen := false
		for _, k := range kinds {
			seen = seen || k == c.Name
		}
		if !seen {
			kinds = append(kinds, c.Name)
		}
	}
	return kinds
}

// calendarOf reads the calendar a request targets. A calendar that cannot be
// read is nil, which allows VEVENT only: that is what a calendar that was
// never written has always done here.
func (b *Backend) calendarOf(t target) *bongov1.Calendar {
	cal, err := b.calendars.Get(t.keyOwner, t.calendar)
	if err != nil {
		return nil
	}
	return cal
}

// allowsTodo reports whether cal takes VTODO and this node can store it.
func (b *Backend) allowsTodo(cal *bongov1.Calendar) bool {
	return b.tasks != nil && store.CalendarAllows(cal, store.ComponentTodo)
}

// components is the set of component kinds a calendar advertises.
func (b *Backend) components(cal *bongov1.Calendar) []string {
	var out []string
	for _, c := range store.CalendarComponents(cal) {
		if c == store.ComponentTodo && b.tasks == nil {
			continue
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return []string{store.ComponentEvent}
	}
	return out
}

// taskCalendarSubscribed reports whether task lives in one of owner's
// subscribed calendars; the stored calendar decides, never the path.
func (b *Backend) taskCalendarSubscribed(owner string, task *bongov1.Task) (bool, error) {
	if task == nil {
		return false, nil
	}
	subscribed, err := b.calendars.CalendarIsSubscribed(owner, task.CalendarId)
	if err != nil {
		return false, fmt.Errorf("reading calendar: %w", err)
	}
	return subscribed, nil
}

// guidIsTask reports whether owner holds a task with the guid. A read error
// other than not-found is returned: the collision check cannot be made.
func (b *Backend) guidIsTask(owner, guid string) (bool, error) {
	if b.tasks == nil {
		return false, nil
	}
	if _, err := b.tasks.Get(owner, guid); err != nil {
		if errors.Is(err, store.ErrTaskNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("reading task: %w", err)
	}
	return true, nil
}

// guidIsEvent is the event counterpart of guidIsTask.
func (b *Backend) guidIsEvent(owner, guid string) (bool, error) {
	if _, err := b.events.Get(owner, guid); err != nil {
		if errors.Is(err, store.ErrEventNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("reading event: %w", err)
	}
	return true, nil
}

// putTodo stores a VTODO PUT. The caller has already resolved the target,
// checked write access and found the target calendar to take VTODO.
func (b *Backend) putTodo(t target, calendar *ical.Calendar, raw []byte, opts *caldav.PutCalendarObjectOptions) (*caldav.CalendarObject, error) {
	owner, guid, calID := t.keyOwner, t.guid, t.calendar

	// One href must map to one object: a guid held by an event is refused.
	if clash, err := b.guidIsEvent(owner, guid); err != nil {
		return nil, err
	} else if clash {
		return nil, httpErr(http.StatusForbidden, "forbidden")
	}

	task := icalevent.TodoToTask(calendar, guid, calID)
	task.IcalRaw = raw

	existing, err := b.tasks.Get(owner, guid)
	if err != nil {
		if !errors.Is(err, store.ErrTaskNotFound) {
			return nil, fmt.Errorf("reading task: %w", err)
		}
		existing = nil
	}
	if existing == nil && !store.ValidObjectName(guid) {
		return nil, httpErr(http.StatusBadRequest, errObjectName)
	}
	// Create with a set guid is an upsert, so a PUT through a shared
	// collection must not overwrite a task kept in another calendar. The
	// answer is the same 403 a read share gives, so it does not confirm the
	// guid exists.
	if t.shared() && existing != nil && existing.CalendarId != calID {
		return nil, httpErr(http.StatusForbidden, "forbidden")
	}
	if subscribed, err := b.taskCalendarSubscribed(owner, existing); err != nil {
		return nil, err
	} else if subscribed {
		return nil, httpErr(http.StatusForbidden, "this calendar is a read-only subscription")
	}

	var want string
	if existing != nil {
		want = store.ContentETagValue(existing.IcalRaw, existing.UpdatedAt)
	}
	if err := checkPreconditions(opts, existing != nil, want); err != nil {
		return nil, err
	}

	var addBytes int64
	if existing != nil {
		task.CreatedAt = existing.CreatedAt
		addBytes = store.TaskRecordSize(task) - store.TaskRecordSize(existing)
	} else {
		addBytes = store.TaskRecordSize(task)
	}
	if err := b.checkQuota(owner, addBytes); err != nil {
		return nil, err
	}

	if existing != nil {
		if err := b.tasks.Update(owner, guid, task); err != nil {
			return nil, saveError("updating task", err)
		}
		b.logger.Info("caldav: task updated", "user", owner, "calendar", calID, "guid", guid)
	} else {
		if _, err := b.tasks.Create(owner, task); err != nil {
			return nil, saveError("creating task", err)
		}
		b.logger.Info("caldav: task created", "user", owner, "calendar", calID, "guid", guid)
	}
	return taskToCalendarObject(t.user, t.calSeg, task)
}

// getTask serves a task through the collection t names. found is false when
// the guid is not a task this collection covers.
func (b *Backend) getTask(ctx context.Context, t target) (obj *caldav.CalendarObject, found bool, err error) {
	task, err := b.tasks.Get(t.keyOwner, t.guid)
	if err != nil {
		if errors.Is(err, store.ErrTaskNotFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading task: %w", err)
	}
	// A grant covers one calendar: a task kept in another is not reachable
	// through this one, and answers as if it did not exist.
	if t.shared() && task.CalendarId != t.calendar {
		return nil, false, nil
	}
	if err := davlimit.Charge(ctx, davlimit.Cost(task.IcalRaw)); err != nil {
		return nil, false, err
	}
	obj, err = taskToCalendarObject(t.user, t.calSeg, task)
	return obj, err == nil, err
}

// deleteTask removes a task through the collection t names. handled is false
// when the guid is not a task this collection covers.
func (b *Backend) deleteTask(t target) (handled bool, err error) {
	task, err := b.tasks.Get(t.keyOwner, t.guid)
	if err != nil {
		if errors.Is(err, store.ErrTaskNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("reading task: %w", err)
	}
	if t.shared() && task.CalendarId != t.calendar {
		return false, nil
	}
	if subscribed, err := b.taskCalendarSubscribed(t.keyOwner, task); err != nil {
		return false, err
	} else if subscribed {
		return false, httpErr(http.StatusForbidden, "this calendar is a read-only subscription")
	}
	if err := b.tasks.Delete(t.keyOwner, t.guid); err != nil {
		b.logger.Warn("caldav: delete task failed", "user", t.keyOwner, "guid", t.guid, "error", err)
		return false, err
	}
	b.logger.Info("caldav: task deleted", "user", t.keyOwner, "guid", t.guid)
	return true, nil
}

// taskToCalendarObject converts a Task to a CalDAV object. The client's own
// bytes are served when stored; a record without them is synthesised.
func taskToCalendarObject(userID, calID string, t *bongov1.Task) (*caldav.CalendarObject, error) {
	return taskObject(userID, calID, t, true)
}

// taskObject is taskToCalendarObject; decode is as for eventObject.
func taskObject(userID, calID string, t *bongov1.Task, decode bool) (*caldav.CalendarObject, error) {
	if !decode && len(t.IcalRaw) > 0 {
		modTime := t.UpdatedAt
		if modTime == 0 {
			modTime = t.CreatedAt
		}
		return storedObject(objectPath(userID, cmp.Or(calID, t.CalendarId), t.Guid), modTime, t.IcalRaw, t.UpdatedAt), nil
	}
	var cal *ical.Calendar
	if len(t.IcalRaw) > 0 {
		if c, err := ical.NewDecoder(bytes.NewReader(t.IcalRaw)).Decode(); err == nil {
			cal = c
		}
	}
	if cal == nil {
		cal = icalevent.SynthesiseTodo(t)
	}
	var buf bytes.Buffer
	if err := ical.NewEncoder(&buf).Encode(cal); err != nil {
		return nil, fmt.Errorf("encoding ical: %w", err)
	}
	if calID == "" {
		calID = t.CalendarId
	}
	modTime := time.Unix(t.UpdatedAt, 0)
	if t.UpdatedAt == 0 {
		modTime = time.Unix(t.CreatedAt, 0)
	}
	return &caldav.CalendarObject{
		Path:          objectPath(userID, calID, t.Guid),
		ModTime:       modTime,
		ContentLength: int64(buf.Len()),
		ETag:          store.ContentETagValue(t.IcalRaw, t.UpdatedAt),
		Data:          cal,
	}, nil
}

// objectMatcher reports whether an object matches a calendar-query. name is the
// component the object holds, and inRange tests one time range against it.
type objectMatcher func(obj *caldav.CalendarObject, name string, inRange func(start, end time.Time) bool) (bool, error)

// newObjectMatcher prepares the filter of query. go-webdav matches everything
// but the time ranges of components: for a recurring component it lists every
// occurrence in a range the client chose, and for a VTODO it knows none. The
// ranges of the VEVENT or VTODO filters are tested here instead, against the
// whole object. A range on any other component (a VALARM) is not tested, so
// the answer may hold more than was asked for; the client filters further.
func newObjectMatcher(query *caldav.CalendarQuery) objectMatcher {
	ranges := map[string][][2]time.Time{}
	filter := takeTimeRanges(query.CompFilter, ranges)
	return func(obj *caldav.CalendarObject, name string, inRange func(start, end time.Time) bool) (bool, error) {
		ok, err := caldav.Match(filter, obj)
		if err != nil || !ok {
			return false, err
		}
		for _, r := range ranges[name] {
			if !inRange(r[0], r[1]) {
				return false, nil
			}
		}
		return true, nil
	}
}

// takeTimeRanges returns f without the time ranges of its component filters and
// adds them to ranges by component name.
func takeTimeRanges(f caldav.CompFilter, ranges map[string][][2]time.Time) caldav.CompFilter {
	if !f.Start.IsZero() || !f.End.IsZero() {
		ranges[f.Name] = append(ranges[f.Name], [2]time.Time{f.Start, f.End})
		f.Start, f.End = time.Time{}, time.Time{}
	}
	comps := make([]caldav.CompFilter, len(f.Comps))
	for i, c := range f.Comps {
		comps[i] = takeTimeRanges(c, ranges)
	}
	f.Comps = comps
	return f
}

// todoObjectInRange reports whether a VTODO of cal lies in the range.
func todoObjectInRange(cal *ical.Calendar, start, end time.Time) bool {
	for _, c := range cal.Children {
		if c.Name == ical.CompToDo && todoInRange(c, start, end) {
			return true
		}
	}
	return false
}

// todoInRange is the RFC 4791 9.9 time-range test for a VTODO. A zero end is
// unbounded. A recurring VTODO, and one whose times cannot be read, is
// included: a client filters further, while a task left out is invisible.
func todoInRange(c *ical.Component, start, end time.Time) bool {
	if c.Props.Get(ical.PropRecurrenceRule) != nil || c.Props.Get(ical.PropRecurrenceDates) != nil {
		return true
	}
	read := func(name string) (t time.Time, set, ok bool) {
		p := c.Props.Get(name)
		if p == nil {
			return time.Time{}, false, true
		}
		at, _, ok := icalevent.PropInstant(p, start.Location())
		return at, true, ok
	}
	dtstart, hasStart, ok1 := read(ical.PropDateTimeStart)
	due, hasDue, ok2 := read(ical.PropDue)
	completed, hasDone, ok3 := read(ical.PropCompleted)
	created, hasCreated, ok4 := read(ical.PropCreated)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return true
	}

	// A zero end stands for "no end".
	endAfter := func(t time.Time) bool { return end.IsZero() || end.After(t) }
	endAtOrAfter := func(t time.Time) bool { return end.IsZero() || !end.Before(t) }
	startAtOrBefore := func(t time.Time) bool { return !start.After(t) }

	switch {
	case hasStart && hasDue:
		return (start.Before(due) || startAtOrBefore(dtstart)) && (endAfter(dtstart) || endAtOrAfter(due))
	case hasStart:
		dur := time.Duration(0)
		if p := c.Props.Get(ical.PropDuration); p != nil {
			if d, err := p.Duration(); err == nil {
				dur = d
			}
		}
		if dur > 0 {
			return startAtOrBefore(dtstart.Add(dur)) && (endAfter(dtstart) || endAtOrAfter(dtstart.Add(dur)))
		}
		return startAtOrBefore(dtstart) && endAfter(dtstart)
	case hasDue:
		return start.Before(due) && endAtOrAfter(due)
	case hasDone && hasCreated:
		return (startAtOrBefore(created) || startAtOrBefore(completed)) && (endAtOrAfter(created) || endAtOrAfter(completed))
	case hasDone:
		return startAtOrBefore(completed) && endAtOrAfter(completed)
	case hasCreated:
		return endAfter(created)
	}
	return true
}
