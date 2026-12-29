package store

import (
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// EventStore manages user calendar events in Pebble via Raft.
type EventStore struct {
	pebble  *PebbleStore
	applier RaftApplier
	search  *SearchManager
	logger  *slog.Logger
}

// NewEventStore creates an EventStore.
func NewEventStore(pebble *PebbleStore, applier RaftApplier) *EventStore {
	return &EventStore{pebble: pebble, applier: applier}
}

// SetLogger sets the logger. Optional: a nil logger is tolerated everywhere,
// following the setter-injection pattern used for the other optional
// dependencies here.
func (s *EventStore) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

// warn logs at warning level when a logger has been injected.
func (s *EventStore) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

// SetSearch sets the search manager for indexing events.
func (s *EventStore) SetSearch(search *SearchManager) {
	s.search = search
}

func eventKey(userID, guid string) []byte {
	return []byte(fmt.Sprintf("/user/%s/event/%s", userID, guid))
}

func eventPrefix(userID string) []byte {
	return []byte(fmt.Sprintf("/user/%s/event/", userID))
}

// Create creates a new event and returns its GUID. It fails with
// ErrRecurrenceCost for a series that costs too much to expand.
func (s *EventStore) Create(userID string, event *bongov1.Event) (string, error) {
	if err := checkCost(eventSet(event), nil); err != nil {
		return "", err
	}
	if event.Guid == "" {
		event.Guid = generateGUID()
	}
	now := time.Now().Unix()
	event.CreatedAt = now
	event.UpdatedAt = now

	data, err := proto.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("marshaling event: %w", err)
	}

	cmd := &bongov1.RaftCommand{
		Op:    bongov1.Op_OP_PUT,
		Key:   eventKey(userID, event.Guid),
		Value: data,
	}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return "", fmt.Errorf("applying event create: %w", err)
	}

	if s.search != nil {
		_ = s.search.IndexEvent(userID, event.Guid, event.Title, event.Description, event.Location, event.StartTime, event.EndTime)
	}

	return event.Guid, nil
}

// ErrEventNotFound is returned by Get when no event has the guid.
var ErrEventNotFound = errors.New("event not found")

// Get returns a single event by GUID.
func (s *EventStore) Get(userID, guid string) (*bongov1.Event, error) {
	data, err := s.pebble.Get(eventKey(userID, guid))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// Matches both, so callers that test the key-level ErrNotFound still work.
			return nil, fmt.Errorf("%w: %w", ErrEventNotFound, err)
		}
		return nil, fmt.Errorf("reading event: %w", err)
	}
	if len(data) == 0 {
		return nil, ErrEventNotFound
	}

	var event bongov1.Event
	if err := proto.Unmarshal(data, &event); err != nil {
		return nil, fmt.Errorf("unmarshaling event: %w", err)
	}
	return &event, nil
}

// Update updates an existing event. Like Create it fails with
// ErrRecurrenceCost, except for a series already stored that way (checkCost).
func (s *EventStore) Update(userID, guid string, event *bongov1.Event) error {
	err := checkCost(eventSet(event), func() *recurrenceSet {
		old, err := s.Get(userID, guid)
		if err != nil {
			return nil
		}
		return eventSet(old)
	})
	if err != nil {
		return err
	}
	return s.Restore(userID, guid, event)
}

// Restore is Update without the check of the recurrence rule, for a caller that
// puts back a record it has just replaced.
func (s *EventStore) Restore(userID, guid string, event *bongov1.Event) error {
	event.Guid = guid
	event.UpdatedAt = time.Now().Unix()

	data, err := proto.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshaling event: %w", err)
	}

	cmd := &bongov1.RaftCommand{
		Op:    bongov1.Op_OP_PUT,
		Key:   eventKey(userID, guid),
		Value: data,
	}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("applying event update: %w", err)
	}

	if s.search != nil {
		_ = s.search.IndexEvent(userID, event.Guid, event.Title, event.Description, event.Location, event.StartTime, event.EndTime)
	}

	return nil
}

// Delete removes an event by GUID.
func (s *EventStore) Delete(userID, guid string) error {
	cmd := &bongov1.RaftCommand{
		Op:  bongov1.Op_OP_DELETE,
		Key: eventKey(userID, guid),
	}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("applying event delete: %w", err)
	}

	if s.search != nil {
		_ = s.search.DeleteEventIndex(userID, guid)
	}

	return nil
}

// ListByDateRange returns events for a user within a time range,
// optionally filtered by calendar ID. Recurring events are expanded.
func (s *EventStore) ListByDateRange(userID string, start, end int64, calendarID string) ([]*bongov1.Event, error) {
	events, _, err := s.ListByDateRangeChecked(userID, start, end, calendarID)
	return events, err
}

// ListByDateRangeChecked is ListByDateRange for a caller that must not miss
// an occurrence. It also returns the series that are over the expander's
// limits (ErrRecurrenceLimit), as stored: the listing holds at most the base
// occurrence of each, so it says nothing about their later occurrences.
func (s *EventStore) ListByDateRangeChecked(userID string, start, end int64, calendarID string) (events, refused []*bongov1.Event, err error) {
	events, refused, _, err = s.listRange(userID, start, end, func(e *bongov1.Event) bool {
		return calendarID == "" || e.CalendarId == calendarID
	}, "", 0)
	return events, refused, err
}

// ListWithReminders is ListByDateRange over the events that have a reminder.
// It stops once it has worked for budget and returns the key to pass as from to
// go on after the last event it read; next is "" when it reached the end. It
// reads at least one event, so a caller that goes on gets through them all.
func (s *EventStore) ListWithReminders(userID string, start, end int64, from string, budget time.Duration) (events []*bongov1.Event, next string, err error) {
	events, _, next, err = s.listRange(userID, start, end, func(e *bongov1.Event) bool {
		return e.ReminderMinutes > 0
	}, from, budget)
	return events, next, err
}

// listRange expands the events keep lets through, from the key from on ("" for
// the first), for at most budget (0 for no bound).
func (s *EventStore) listRange(userID string, start, end int64, keep func(*bongov1.Event) bool, from string, budget time.Duration) (events, refused []*bongov1.Event, next string, err error) {
	prefix := eventPrefix(userID)
	lower := prefix
	if from > string(prefix) {
		lower = []byte(from)
	}
	iter, err := s.pebble.RangeScan(lower, prefixUpperBound(prefix))
	if err != nil {
		return nil, nil, "", fmt.Errorf("scanning events: %w", err)
	}
	defer iter.Close()

	began, read := time.Now(), false

	left := listCloneCap
	for iter.Next() {
		if budget > 0 && read && time.Since(began) > budget {
			next = string(iter.Key())
			break
		}
		read = true
		val, err := iter.Value()
		if err != nil {
			continue
		}
		var event bongov1.Event
		if err := proto.Unmarshal(val, &event); err != nil {
			continue
		}

		if !keep(&event) {
			continue
		}

		// Expand recurring events.
		//
		// A recurrence that will not parse falls back to the base occurrence
		// rather than being skipped. Skipping meant an event with an RRULE this
		// parser rejects vanished from every view -- agenda, month, CalDAV --
		// with no error to the user and no log line, so it read as data loss.
		// Showing the single base occurrence is wrong about the repeats but
		// keeps the event, its time and its title visible, which is the far
		// better failure. A series over the expander's limits is shown the
		// same way.
		if event.Rrule != "" {
			expanded, err := expandWithin(&event, start, end, &left)
			if err == nil {
				events = append(events, expanded...)
				continue
			}
			if errors.Is(err, ErrRecurrenceLimit) {
				refused = append(refused, &event)
			}
			// The rule is logged up to the length the expander reads.
			s.warn("calendar: recurrence rule did not parse, showing base occurrence only",
				"event", event.Guid, "rrule", event.Rrule[:min(len(event.Rrule), maxRuleLen)], "error", err)
		}

		// Check time range overlap: event overlaps range if event.start < range.end AND event.end > range.start.
		if event.StartTime < end && event.EndTime > start {
			events = append(events, &event)
		}
	}

	sort.Slice(events, func(i, j int) bool {
		return events[i].StartTime < events[j].StartTime
	})

	return events, refused, next, nil
}

// ListAll returns events for a user with pagination.
func (s *EventStore) ListAll(userID string, offset, limit int) ([]*bongov1.Event, int, error) {
	iter, err := s.pebble.PrefixScan(eventPrefix(userID))
	if err != nil {
		return nil, 0, fmt.Errorf("scanning events: %w", err)
	}
	defer iter.Close()

	var events []*bongov1.Event
	total := 0
	for iter.Next() {
		total++
		if total <= offset || (limit > 0 && len(events) >= limit) {
			continue
		}
		val, err := iter.Value()
		if err != nil {
			continue
		}
		var event bongov1.Event
		if err := proto.Unmarshal(val, &event); err != nil {
			continue
		}
		events = append(events, &event)
	}

	return events, total, nil
}
