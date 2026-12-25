package imap

import (
	"bytes"
	"fmt"
	"log/slog"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/bongo-project/bongo/internal/store"
	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// HEADER compares the header that was named, with and without the index, and
// inside NOT and OR.
func TestSearchHeaderComparesThatHeader(t *testing.T) {
	ps, err := store.NewPebbleStore(t.TempDir() + "/pebble")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	blobs, err := store.NewBlobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sm, err := store.NewSearchManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	ms := newDirectMailboxStore(ps)
	if err := ms.CreateMailbox("u1", "INBOX"); err != nil {
		t.Fatal(err)
	}
	// UID 2 repeats the header values of UID 1 in its subject and body.
	for i, m := range []struct{ id, subject, extra, body string }{
		{"<one@example.org>", "Report", "X-Project: Alpha beta\r\n", "plain"},
		{"<two@example.org>", "one@example.org Alpha beta", "", "Message-Id: <one@example.org> X-Project: Alpha beta"},
		{"<three@example.org>", "Report", "X-Project: gamma\r\n", "plain"},
	} {
		raw := []byte(fmt.Sprintf("From: a@example.org\r\nMessage-Id: %s\r\nSubject: %s\r\n%s\r\n%s\r\n", m.id, m.subject, m.extra, m.body))
		hash, size, err := blobs.PutReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		guid := fmt.Sprint("g", i+1)
		meta := &bongov1.MailMeta{Guid: guid, Subject: m.subject, MessageId: m.id, ReceivedAt: 1, RawMessage: &bongov1.BlobRef{Hash: hash, Size: size}}
		if _, err := ms.DeliverMessage("u1", "INBOX", meta, 0); err != nil {
			t.Fatal(err)
		}
		if err := sm.IndexMail("u1", guid, m.subject, "a@example.org", nil, m.body, 1, false, nil); err != nil {
			t.Fatal(err)
		}
	}

	hdr := func(k, v string) imap.SearchCriteria {
		return imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: k, Value: v}}}
	}
	subjectAnd := hdr("Subject", "Report")
	subjectAnd.Header = append(subjectAnd.Header, hdr("X-Project", "gamma").Header...)
	for _, tt := range []struct {
		name string
		crit imap.SearchCriteria
		want string
	}{
		{"message id", hdr("Message-ID", "<one@example.org>"), "[1]"},
		{"message id, part of it", hdr("message-id", "ONE@example"), "[1]"},
		{"other header", hdr("X-Project", "alpha BETA"), "[1]"},
		{"header present", hdr("X-Project", ""), "[1 3]"},
		{"nothing has it", hdr("X-Other", "alpha"), "[]"},
		{"with an indexed header", subjectAnd, "[3]"},
		{"not", imap.SearchCriteria{Not: []imap.SearchCriteria{hdr("X-Project", "alpha")}}, "[2 3]"},
		{"not an indexed header", imap.SearchCriteria{Not: []imap.SearchCriteria{hdr("Subject", "Report")}}, "[2]"},
		{"or", imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{hdr("X-Project", "gamma"), hdr("Message-Id", "two@")}}}, "[2 3]"},
	} {
		for _, index := range []*store.SearchManager{sm, nil} {
			t.Run(fmt.Sprintf("%s, index %v", tt.name, index != nil), func(t *testing.T) {
				s := &session{mailboxes: ms, pebble: ps, blobs: blobs, search: index, logger: slog.New(slog.DiscardHandler), userID: "u1", selectedMailbox: "INBOX"}
				got, err := s.Search(imapserver.NumKindUID, &tt.crit, nil)
				if err != nil {
					t.Fatal(err)
				}
				if uids := fmt.Sprint(got.AllUIDs()); uids != tt.want {
					t.Errorf("UIDs = %s, want %s", uids, tt.want)
				}
			})
		}
	}
	if got, err := searchBleve(sm, "u1", &imap.SearchCriteria{Header: hdr("Message-Id", "one@example.org").Header}); err != nil || len(got) != 0 {
		t.Errorf("the index answered for a header it does not hold: %v %v", got, err)
	}
}
