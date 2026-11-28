package store

import (
	"bytes"
	"fmt"
	"log/slog"

	"github.com/bongo-project/bongo/internal/disclaimer"
	"github.com/bongo-project/bongo/internal/observability"
)

// DisclaimerPlanner decides, for one outbound submission, whether the
// sender's domain has a disclaimer to add. Web compose and SMTP submission
// both call it, so the decision lives in one place.
//
// The domain is the sending user's primary-address domain, mapped through
// alias_of to the domain that owns the setting. It does not follow the From
// header or a send-as address.
type DisclaimerPlanner struct {
	Policies *DisclaimerStore
	Pebble   *PebbleStore
}

// DisclaimerPlan is the disclaimer one sender's mail receives.
type DisclaimerPlan struct {
	Domain        string
	Text          disclaimer.Text
	AllRecipients bool
}

// Plan returns the disclaimer that applies to a message from userID, or nil
// when none does: the domain has none, it is off, or it is limited to
// external recipients and there are none. An error means the setting could not
// be read; the caller must refuse the message rather than send it without.
func (p *DisclaimerPlanner) Plan(userID string, hasExternal bool) (*DisclaimerPlan, error) {
	if p == nil || p.Policies == nil || p.Pebble == nil {
		return nil, nil
	}
	domain, err := (&UserDomains{Pebble: p.Pebble}).UserDomain(userID)
	if err != nil {
		return nil, fmt.Errorf("disclaimer plan: %w", err)
	}
	target, isAlias, err := DomainAliasOf(p.Pebble, domain)
	if err != nil {
		return nil, fmt.Errorf("disclaimer plan: %w", err)
	}
	if isAlias {
		domain = target
	}
	d, err := p.Policies.Get(domain)
	if err != nil {
		return nil, fmt.Errorf("disclaimer plan: %w", err)
	}
	if d == nil || !d.Enabled {
		return nil, nil
	}
	if !d.AllRecipients && !hasExternal {
		return nil, nil
	}
	t := DisclaimerText(d)
	if t.Plain == "" {
		return nil, nil
	}
	return &DisclaimerPlan{Domain: domain, Text: t, AllRecipients: d.AllRecipients}, nil
}

// DisclaimerCopies are the three byte strings a submission is stored as.
type DisclaimerCopies struct {
	// Local goes to local recipients and group members.
	Local []byte
	// Relay goes to the outbound queue.
	Relay []byte
	// Sent is the sender's own copy.
	Sent []byte
	// Result is what happened to the message.
	Result disclaimer.Result
}

// Apply builds the copies of raw. With the external-only option the relay and
// Sent copies carry the disclaimer and the local copy does not; with the
// option off every copy carries it. A message the disclaimer must not change
// comes back identical for every copy, as does one with the option on and no
// external recipient.
func (pl *DisclaimerPlan) Apply(raw []byte, hasExternal bool) DisclaimerCopies {
	if !pl.AllRecipients && !hasExternal {
		return DisclaimerCopies{Local: raw, Relay: raw, Sent: raw}
	}
	out, res := disclaimer.Apply(raw, pl.Text, pl.Domain)
	if !res.Applied {
		return DisclaimerCopies{Local: raw, Relay: raw, Sent: raw, Result: res}
	}
	c := DisclaimerCopies{Local: raw, Relay: out, Sent: out, Result: res}
	if pl.AllRecipients {
		c.Local = out
	}
	return c
}

// Differs reports whether the local and relay copies are different bytes.
func (c DisclaimerCopies) Differs() bool { return !bytes.Equal(c.Local, c.Relay) }

// Record counts the outcome of one disclaimer attempt. A message left alone
// because of PGP armour or a structure that cannot be read is also logged;
// the log carries the user and domain, never message content.
func (pl *DisclaimerPlan) Record(logger *slog.Logger, userID string, res disclaimer.Result) {
	switch {
	case res.Applied:
		observability.DisclaimerAppliedTotal.Inc()
	case res.Reason == "" || res.Reason == disclaimer.ReasonEmpty:
	default:
		observability.DisclaimerSkippedTotal.WithLabelValues(res.Reason).Inc()
		if logger != nil && (res.Reason == disclaimer.ReasonInlinePGP || res.Reason == disclaimer.ReasonUnparseable) {
			logger.Warn("disclaimer: message sent without disclaimer", "user", userID, "domain", pl.Domain, "reason", res.Reason)
		}
	}
}
