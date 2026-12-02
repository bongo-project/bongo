package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/cockroachdb/pebble"
	"google.golang.org/protobuf/proto"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// openQuietPebble opens a Pebble directory without its log output, which
// would bury the report (every reopen prints its WAL replay).
func openQuietPebble(dir string) (*store.PebbleStore, error) {
	return store.NewPebbleStore(dir, store.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
}

// Pebble key classes for the logical breakdown. The sums are key plus value
// bytes before compression, so they say what the data is, not what it costs on
// disk; the report prints them beside the on-disk Pebble bytes.
const (
	pkMail           = "user_mail_meta"
	pkMailboxMsg     = "user_mailbox_msg"
	pkMailboxMeta    = "user_mailbox_meta"
	pkProfile        = "user_profile"
	pkPreferences    = "user_preferences"
	pkUserOther      = "user_other"
	pkSystemAddress  = "system_address"
	pkSystemOther    = "system_other"
	pkRaft           = "raft"
	pkOther          = "other"
	blobKindMessage  = "message"
	blobKindAttach   = "attachment"
	blobKindOrphaned = "unreferenced"
)

var pebbleKeyClasses = []string{
	pkMail, pkMailboxMsg, pkMailboxMeta, pkProfile, pkPreferences, pkUserOther,
	pkSystemAddress, pkSystemOther, pkRaft, pkOther,
}

// classifyPebbleKey names the key space of a Pebble key (see the key table in
// CLAUDE.md).
func classifyPebbleKey(key []byte) string {
	k := string(key)
	switch {
	case strings.HasPrefix(k, "_raft/"):
		return pkRaft
	case strings.HasPrefix(k, "/system/address/"):
		return pkSystemAddress
	case strings.HasPrefix(k, "/system/"):
		return pkSystemOther
	case strings.HasPrefix(k, "/user/"):
		// /user/{id}/{rest}
		_, rest, ok := strings.Cut(k[len("/user/"):], "/")
		if !ok {
			return pkUserOther
		}
		switch {
		case strings.HasPrefix(rest, "mail/"):
			return pkMail
		case strings.HasPrefix(rest, "mailboxid/"):
			return pkMailboxMeta
		case strings.HasPrefix(rest, "mailbox/"):
			if strings.Contains(rest, "/msg/") {
				return pkMailboxMsg
			}
			return pkMailboxMeta
		case rest == "profile":
			return pkProfile
		case rest == "preferences":
			return pkPreferences
		}
		return pkUserOther
	}
	return pkOther
}

// keySum is the logical size of one key class.
type keySum struct {
	Keys       int64 `json:"keys"`
	KeyBytes   int64 `json:"key_bytes"`
	ValueBytes int64 `json:"value_bytes"`
}

// Bytes is key plus value.
func (k keySum) Bytes() int64 { return k.KeyBytes + k.ValueBytes }

// pebbleBreakdown is the logical content of one Pebble database.
type pebbleBreakdown struct {
	Classes map[string]*keySum `json:"classes"`
	Total   keySum             `json:"total"`
	// FirstUser is the id of the first profile key seen (lowest key order).
	FirstUser string `json:"-"`
}

func newPebbleBreakdown() *pebbleBreakdown {
	return &pebbleBreakdown{Classes: map[string]*keySum{}}
}

func (b *pebbleBreakdown) add(key, value []byte) {
	cls := classifyPebbleKey(key)
	if cls == pkProfile && b.FirstUser == "" {
		b.FirstUser, _, _ = strings.Cut(strings.TrimPrefix(string(key), "/user/"), "/")
	}
	s := b.Classes[cls]
	if s == nil {
		s = &keySum{}
		b.Classes[cls] = s
	}
	for _, t := range []*keySum{s, &b.Total} {
		t.Keys++
		t.KeyBytes += int64(len(key))
		t.ValueBytes += int64(len(value))
	}
}

// scanPebble sums every key of an open database by class. For each mail record
// it also tells onMail which blobs the message holds, so the blob store can be
// split into message and attachment blobs afterwards.
func scanPebble(db *pebble.DB, onMail func(meta *bongov1.MailMeta)) (*pebbleBreakdown, error) {
	it, err := db.NewIter(&pebble.IterOptions{})
	if err != nil {
		return nil, fmt.Errorf("pebble iterator: %w", err)
	}
	out := newPebbleBreakdown()
	for ok := it.First(); ok; ok = it.Next() {
		key, val := it.Key(), it.Value()
		out.add(key, val)
		if onMail != nil && classifyPebbleKey(key) == pkMail && bytes.Count(key, []byte("/")) == 4 {
			var m bongov1.MailMeta
			if err := proto.Unmarshal(val, &m); err == nil {
				onMail(&m)
			}
		}
	}
	if err := it.Close(); err != nil {
		return nil, fmt.Errorf("pebble iterator close: %w", err)
	}
	return out, nil
}

// blobKinds maps a blob hash to the kind of record that holds it.
type blobKinds map[string]string

// noteMail records the blobs of one message. A hash that is both a message and
// an attachment of another message counts as a message.
func (k blobKinds) noteMail(m *bongov1.MailMeta) {
	if h := m.GetRawMessage().GetHash(); h != "" {
		k[h] = blobKindMessage
	}
	for _, a := range m.GetAttachments() {
		if h := a.GetHash(); h != "" {
			if _, ok := k[h]; !ok {
				k[h] = blobKindAttach
			}
		}
	}
}

// kindOf returns the kind of a blob, "unreferenced" when no message names it.
func (k blobKinds) kindOf(hash string) string {
	if v, ok := k[hash]; ok {
		return v
	}
	return blobKindOrphaned
}
