package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Schedule inbox (RFC 6638): the iTIP messages a CalDAV client finds in its
// scheduling inbox collection.
//
//	/user/{uid}/schedinbox/{20-digit unix nanos}-{id}
//
// The value is the sanitised iCalendar object (METHOD kept, alarms removed),
// not a protobuf. The zero-padded time puts a prefix scan in arrival order,
// oldest first. The id is chosen by the caller from the delivery that
// produced the item, so a delivery that is retried after a crash places its
// item once. Every scanner of the /user/ tree filters by the type segment, so
// a non-protobuf value under "schedinbox" is never decoded.
//
// Writes are single PUT and DELETE commands: an older node applies them
// correctly, and no composite command is involved.

const (
	// MaxScheduleInboxItems and MaxScheduleInboxBytes are the most one user
	// keeps. Placing more drops items (Place says which).
	MaxScheduleInboxItems = 500
	MaxScheduleInboxBytes = 8 << 20
	// MaxScheduleItemBytes is the largest item.
	MaxScheduleItemBytes = 64 << 10
)

// ErrScheduleItemTooLarge means an item is over MaxScheduleItemBytes.
var ErrScheduleItemTooLarge = errors.New("schedule inbox item is too large")

// scheduleGroupLen is the length of the sender group at the end of an id made
// by ScheduleItemID.
const scheduleGroupLen = 8

// scheduleVouched ends an id whose item came from its organiser.
const scheduleVouched = "1"

// ScheduleItemID makes the id of an item from the delivery that produced it and
// the domain of its verified sender, "" when nothing vouched for the sender.
// organiser says that the verified sender is the ORGANIZER the item names; ids
// made before it was recorded do not say so. The same delivery gives the same
// id, so a retry places the item once.
func ScheduleItemID(delivery, senderDomain string, organiser bool) string {
	d := sha256.Sum256([]byte(delivery))
	group := strings.Repeat("0", scheduleGroupLen)
	if senderDomain != "" {
		g := sha256.Sum256([]byte(strings.ToLower(senderDomain)))
		group = hex.EncodeToString(g[:])[:scheduleGroupLen]
	}
	id := hex.EncodeToString(d[:16]) + group
	if organiser {
		id += scheduleVouched
	}
	return id
}

// scheduleGroup is the sender group in an item name. Items placed before ids
// had one form a group of their own.
func scheduleGroup(name string) string {
	id := name[21:]
	if len(id) != 32+scheduleGroupLen && !scheduleFromOrganiser(name) {
		return ""
	}
	return id[32 : 32+scheduleGroupLen]
}

// scheduleFromOrganiser reports whether an item name says that the verified
// sender was the organiser.
func scheduleFromOrganiser(name string) bool {
	return len(name) == 21+32+scheduleGroupLen+1 && strings.HasSuffix(name, scheduleVouched)
}

// ErrScheduleItemNotFound means no inbox item has the requested name.
var ErrScheduleItemNotFound = errors.New("schedule inbox item not found")

// scheduleItemName is the shape of an item name: the padded nanoseconds, a
// hyphen and a lower-case hex id. Names reach keys, so nothing else is let in.
var scheduleItemName = regexp.MustCompile(`^[0-9]{20}-[0-9a-f]{8,64}$`)

// ValidScheduleItemName reports whether name can be an inbox item name.
func ValidScheduleItemName(name string) bool { return scheduleItemName.MatchString(name) }

// ValidScheduleItemID reports whether id can be the id part of an item.
func ValidScheduleItemID(id string) bool {
	return scheduleItemName.MatchString("00000000000000000000-" + id)
}

// ScheduleItem is one inbox item.
type ScheduleItem struct {
	// Name is the key suffix, and the resource name without ".ics".
	Name string
	// Received is the time the item was placed.
	Received time.Time
	// FromOrganiser is set when the item's verified sender is its ORGANIZER.
	FromOrganiser bool
	// Data is the iCalendar object.
	Data []byte
	size int
}

// ScheduleInboxStore keeps the schedule inboxes.
type ScheduleInboxStore struct {
	pebble  *PebbleStore
	applier RaftApplier
	now     func() time.Time
	// locks serialise place-and-trim per user on this node. The cap is soft
	// across nodes: two nodes placing at once may leave a few items over it
	// until the next placement trims them.
	locks [64]sync.Mutex
}

// NewScheduleInboxStore creates a ScheduleInboxStore.
func NewScheduleInboxStore(pebble *PebbleStore, applier RaftApplier) *ScheduleInboxStore {
	return &ScheduleInboxStore{pebble: pebble, applier: applier, now: time.Now}
}

func scheduleInboxPrefix(userID string) []byte {
	return []byte("/user/" + userID + "/schedinbox/")
}

func scheduleInboxKey(userID, name string) []byte {
	return append(scheduleInboxPrefix(userID), name...)
}

func (s *ScheduleInboxStore) lockFor(userID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return &s.locks[h.Sum32()%uint32(len(s.locks))]
}

// Place adds an item to the user's inbox unless an item with this id is
// already there. While the inbox is over MaxScheduleInboxItems or
// MaxScheduleInboxBytes, the oldest item of the sender group with the most
// bytes is dropped, so a flood from one domain, or from senders nobody vouched
// for, removes its own items first. A failed trim is reported after the item
// itself was stored.
func (s *ScheduleInboxStore) Place(userID, id string, data []byte) error {
	if !ValidScheduleItemID(id) {
		return errors.New("schedule inbox: invalid item id")
	}
	if len(data) > MaxScheduleItemBytes {
		return ErrScheduleItemTooLarge
	}
	mu := s.lockFor(userID)
	mu.Lock()
	defer mu.Unlock()

	items, err := s.list(userID, false)
	if err != nil {
		return err
	}
	for _, it := range items {
		if strings.HasSuffix(it.Name, "-"+id) {
			return nil
		}
	}
	name := fmt.Sprintf("%020d-%s", s.now().UnixNano(), id)
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_PUT, Key: scheduleInboxKey(userID, name), Value: data}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("applying schedule inbox put: %w", err)
	}
	items = append(items, ScheduleItem{Name: name, size: len(data)})
	total, groups := 0, map[string]int{}
	for _, it := range items {
		total += itemWeight(it)
		groups[scheduleGroup(it.Name)] += itemWeight(it)
	}
	for len(items) > MaxScheduleInboxItems || total > MaxScheduleInboxBytes {
		drop, most := 0, -1
		for i, it := range items {
			// Items are oldest first, so the first of a group is its oldest.
			if n := groups[scheduleGroup(it.Name)]; n > most {
				drop, most = i, n
			}
		}
		it := items[drop]
		if err := s.remove(userID, it.Name); err != nil {
			return err
		}
		total -= itemWeight(it)
		groups[scheduleGroup(it.Name)] -= itemWeight(it)
		items = slices.Delete(items, drop, drop+1)
	}
	return nil
}

// itemWeight is what an item counts for. Small items count the share they take
// of MaxScheduleInboxItems, so many of them weigh as much as a few large ones.
func itemWeight(it ScheduleItem) int {
	return max(it.size, MaxScheduleInboxBytes/MaxScheduleInboxItems)
}

// List returns the user's items, oldest first.
func (s *ScheduleInboxStore) List(userID string) ([]ScheduleItem, error) {
	return s.list(userID, true)
}

func (s *ScheduleInboxStore) list(userID string, withData bool) ([]ScheduleItem, error) {
	prefix := scheduleInboxPrefix(userID)
	iter, err := s.pebble.PrefixScan(prefix)
	if err != nil {
		return nil, fmt.Errorf("listing schedule inbox: %w", err)
	}
	defer iter.Close()
	var out []ScheduleItem
	for iter.Next() {
		name := string(iter.Key()[len(prefix):])
		if !ValidScheduleItemName(name) {
			continue
		}
		v, err := iter.Value()
		if err != nil {
			return nil, fmt.Errorf("reading schedule inbox item: %w", err)
		}
		it := ScheduleItem{Name: name, Received: scheduleItemTime(name), FromOrganiser: scheduleFromOrganiser(name), size: len(v)}
		if withData {
			it.Data = append([]byte(nil), v...)
		}
		out = append(out, it)
	}
	return out, nil
}

// Get returns one item.
func (s *ScheduleInboxStore) Get(userID, name string) (*ScheduleItem, error) {
	if !ValidScheduleItemName(name) {
		return nil, ErrScheduleItemNotFound
	}
	v, err := s.pebble.Get(scheduleInboxKey(userID, name))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrScheduleItemNotFound
		}
		return nil, fmt.Errorf("reading schedule inbox item: %w", err)
	}
	return &ScheduleItem{Name: name, Received: scheduleItemTime(name), FromOrganiser: scheduleFromOrganiser(name), Data: v}, nil
}

// Delete removes one item. Removing a missing item is not an error.
func (s *ScheduleInboxStore) Delete(userID, name string) error {
	if !ValidScheduleItemName(name) {
		return ErrScheduleItemNotFound
	}
	return s.remove(userID, name)
}

func (s *ScheduleInboxStore) remove(userID, name string) error {
	cmd := &bongov1.RaftCommand{Op: bongov1.Op_OP_DELETE, Key: scheduleInboxKey(userID, name)}
	if err := s.applier.ApplyCommand(cmd, 5*time.Second); err != nil {
		return fmt.Errorf("applying schedule inbox delete: %w", err)
	}
	return nil
}

func scheduleItemTime(name string) time.Time {
	n, err := strconv.ParseInt(name[:20], 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, n)
}
