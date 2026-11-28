package handlers

import (
	"fmt"

	"github.com/bongo-project/bongo/internal/store"
)

// SetDisclaimers sets the lookup of the sender domain's disclaimer. Without
// it no disclaimer is added.
func (h *ComposeHandler) SetDisclaimers(p *store.DisclaimerPlanner) { h.disclaimers = p }

// Disclaimers returns the disclaimer lookup, or nil.
func (h *ComposeHandler) Disclaimers() *store.DisclaimerPlanner { return h.disclaimers }

// applyDisclaimer adds the sender domain's disclaimer to a message about to be
// stored and sent. rawMsg is what every recipient would receive and sentMsg
// the sender's own copy (rawMsg plus a Bcc header). It returns the copy for
// local recipients and group members, the copy for the outbound queue, and the
// Sent copy. With the external-only option the local copy stays as it was; a
// message with no external recipient is not changed at all.
//
// An error means the setting could not be read. The caller must refuse the
// send before anything is stored: sending without the disclaimer would be
// the wrong failure.
//
// Generated mail (calendar invitations) and drafts do not pass through here.
func (h *ComposeHandler) applyDisclaimer(userID string, rawMsg, sentMsg []byte, hasExternal bool) (localMsg, relayMsg, sent []byte, err error) {
	plan, err := h.disclaimers.Plan(userID, hasExternal)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading disclaimer: %w", err)
	}
	if plan == nil {
		return rawMsg, rawMsg, sentMsg, nil
	}
	c := plan.Apply(rawMsg, hasExternal)
	sent = c.Sent
	if string(sentMsg) != string(rawMsg) {
		sent = plan.Apply(sentMsg, hasExternal).Sent
	}
	plan.Record(h.logger, userID, c.Result)
	return c.Local, c.Relay, sent, nil
}
