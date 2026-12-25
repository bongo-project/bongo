package handlers

import (
	"context"
	"fmt"

	"github.com/bongo-project/bongo/internal/journal"
)

// MessageJournaler copies a message about to be sent to its domains' journal
// addresses. *journal.Journaler is the production implementation.
type MessageJournaler interface {
	Journal(ctx context.Context, m journal.Message) error
}

// SetJournaler sets the journaler. With none set nothing is journaled.
func (h *ComposeHandler) SetJournaler(j MessageJournaler) { h.journaler = j }

// journalSend describes one web send for the journal.
type journalSend struct {
	userID   string
	sendID   string // "" for a send without a retry key
	from     string
	raw      []byte // the message as sent: no Bcc header, after any footer
	rawHash  string // its blob, a skeleton when split
	split    bool
	local    []string
	external []string
	groups   []string
	// groupMembers lists the member copies per group address.
	groupMembers map[string][]string
	log          *sendLog // nil when the send keeps no send log
}

// journalMessage writes the journal reports of a web send. It runs before any
// local, member or external copy is enqueued and before the Sent copy, so a
// failure leaves nothing sent. With a send log, a retry of the same send ID
// writes each domain's report once (log step journal/{domain}, and ids derived
// from the send ID that the journaler also checks for). The report writes and
// the later enqueues are separate writes and not atomic: a crash between a
// report and its marker repeats that one report.
func (h *ComposeHandler) journalMessage(ctx context.Context, s journalSend) error {
	if h.journaler == nil {
		return nil
	}
	hash := s.rawHash
	if s.split {
		// The skeleton is not the message; the journal copy shares the whole
		// raw message, so store it (content addressed, stored once).
		var err error
		if hash, err = h.blobs.Put(s.raw); err != nil {
			return fmt.Errorf("storing message for journal: %w", err)
		}
	}
	m := journal.Message{
		EnvelopeSender: s.from,
		AuthUserID:     s.userID,
		Local:          s.local,
		External:       s.external,
		Groups:         s.groups,
		GroupMembers:   s.groupMembers,
		BlobHash:       hash,
	}
	if s.log != nil && s.sendID != "" {
		m.ID = func(domain string) string {
			return derivedSendID(s.userID, s.sendID, "journal:"+domain).String()
		}
		m.Done = func(domain string) (bool, error) { return s.log.done("journal/" + domain) }
		m.Mark = func(domain string) error { return s.log.mark("journal/" + domain) }
	}
	return h.journaler.Journal(ctx, m)
}

// groupAddrs lists the group addresses a send was addressed to.
func groupAddrs(groups []composeGroup) []string {
	out := make([]string, len(groups))
	for i, g := range groups {
		out[i] = g.addr
	}
	return out
}
