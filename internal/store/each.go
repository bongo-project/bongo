package store

import (
	"context"
	"fmt"

	"google.golang.org/protobuf/proto"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// eachRecord calls fn for every record under prefix, in key order, holding one
// at a time. It stops at the first error of fn and when ctx ends, and returns
// that error. A record that cannot be read or decoded is skipped, as in the
// listings.
func eachRecord[T any, P interface {
	*T
	proto.Message
}](ctx context.Context, ps *PebbleStore, prefix []byte, fn func(P) error) error {
	iter, err := ps.PrefixScan(prefix)
	if err != nil {
		return fmt.Errorf("scanning records: %w", err)
	}
	defer iter.Close()
	for iter.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		val, err := iter.Value()
		if err != nil {
			continue
		}
		rec := P(new(T))
		if err := proto.Unmarshal(val, rec); err != nil {
			continue
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return nil
}

// Each calls fn for every event of the user, one at a time (eachRecord).
func (s *EventStore) Each(ctx context.Context, userID string, fn func(*bongov1.Event) error) error {
	return eachRecord(ctx, s.pebble, eventPrefix(userID), fn)
}

// Each calls fn for every task of the user, one at a time (eachRecord).
func (s *TaskStore) Each(ctx context.Context, userID string, fn func(*bongov1.Task) error) error {
	return eachRecord(ctx, s.pebble, taskPrefix(userID), fn)
}

// EachInBook calls fn for every contact filed in one address book, one at a
// time (eachRecord). Both "" and "default" mean the default book.
func (s *ContactStore) EachInBook(ctx context.Context, userID, bookID string, fn func(*bongov1.Contact) error) error {
	if bookID == "" {
		bookID = DefaultAddressBookID
	}
	return eachRecord(ctx, s.pebble, contactPrefix(userID), func(c *bongov1.Contact) error {
		if ContactBook(c) != bookID {
			return nil
		}
		return fn(c)
	})
}
