package smtp

import (
	"bytes"
	"io"
	"strings"

	"github.com/bongo-project/bongo/internal/observability"
	"github.com/bongo-project/bongo/internal/store"
)

// DisclaimerPlanner decides which disclaimer, if any, the sending user's
// domain adds. *store.DisclaimerPlanner is the production implementation.
type DisclaimerPlanner interface {
	Plan(userID string, hasExternal bool) (*store.DisclaimerPlan, error)
}

// SetDisclaimers sets the lookup of the sender domain's disclaimer. With none
// set no disclaimer is added.
func (b *Backend) SetDisclaimers(p DisclaimerPlanner) { b.disclaimers = p }

// Disclaimers returns the disclaimer lookup, or nil.
func (b *Backend) Disclaimers() DisclaimerPlanner { return b.disclaimers }

// disclaimerPlan returns the disclaimer for the current transaction, or nil.
// Only authenticated submission is looked up: mail arriving on the MX port is
// never from the domain's users, whatever its From header says.
func (s *Session) disclaimerPlan() (*store.DisclaimerPlan, error) {
	if !s.submission || !s.authed || s.userID == "" || s.backend.disclaimers == nil {
		return nil, nil
	}
	return s.backend.disclaimers.Plan(s.userID, len(s.externalRcpts) > 0)
}

// dataDisclaimer stores and routes a message that gets a disclaimer. The
// message is read whole (go-smtp bounds it) because the disclaimer changes
// the body. The relay copy and the local copy are separate blobs when they
// differ, and the group loop header goes only into the local one. The queue
// worker and delivery split attachments and the worker signs DKIM after this,
// so the bytes stored and sent are the bytes that were changed here.
func (s *Session) dataDisclaimer(sd splitDeliverer, plan *store.DisclaimerPlan, r io.Reader, prefix, groupHdr, sourceIP string) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		observability.SMTPMessagesTotal.WithLabelValues("rejected").Inc()
		return s.dataFailure("read message", err)
	}
	hasExternal := len(s.externalRcpts) > 0
	c := plan.Apply(raw, hasExternal)
	plan.Record(s.logger, s.userID, c.Result)

	var relayHash, localHash string
	if hasExternal {
		relayHash, err = sd.StoreBlob(io.MultiReader(strings.NewReader(prefix), bytes.NewReader(c.Relay)))
		if err != nil {
			observability.SMTPMessagesTotal.WithLabelValues("rejected").Inc()
			return s.dataFailure("store blob", err)
		}
	}
	if len(s.localRcpts) > 0 {
		if hasExternal && groupHdr == "" && bytes.Equal(c.Local, c.Relay) {
			localHash = relayHash
		} else {
			localHash, err = sd.StoreBlob(io.MultiReader(strings.NewReader(groupHdr+prefix), bytes.NewReader(c.Local)))
			if err != nil {
				observability.SMTPMessagesTotal.WithLabelValues("rejected").Inc()
				return s.dataFailure("store blob", err)
			}
		}
	}
	// The journal copy is the message as sent: the relay copy when there is
	// one, else the local copy without the group loop header.
	if s.backend.journaler != nil {
		journalHash := relayHash
		if journalHash == "" && groupHdr == "" {
			journalHash = localHash
		}
		if journalHash == "" {
			journalHash, err = sd.StoreBlob(io.MultiReader(strings.NewReader(prefix), bytes.NewReader(c.Local)))
			if err != nil {
				observability.SMTPMessagesTotal.WithLabelValues("rejected").Inc()
				return s.dataFailure("store blob", err)
			}
		}
		if err := s.journalMessage(journalHash); err != nil {
			observability.SMTPMessagesTotal.WithLabelValues("rejected").Inc()
			return err
		}
	}
	if err := s.finishSplit(sd, relayHash, localHash, sourceIP); err != nil {
		return err
	}
	observability.SMTPMessagesTotal.WithLabelValues("accepted").Inc()
	s.logAccepted(relayHashOr(relayHash, localHash))
	return nil
}

// relayHashOr returns the relay blob hash, or the local one when nothing is relayed.
func relayHashOr(relay, local string) string {
	if relay != "" {
		return relay
	}
	return local
}
