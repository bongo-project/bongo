// Package journal copies the mail of a domain's users to a journal address.
//
// Journaling happens at acceptance, at the point where a message is handed to
// the local spool and the outbound queue, not in the deliver stage. The spool
// holds one envelope per recipient, so the deliver stage sees one recipient
// and cannot list the whole envelope, journal once per message, or still
// answer the sender with a temporary error after a 250. At acceptance the
// whole recipient set (Bcc included) is known, a message sent and received
// inside one domain is one report, and a failure is a real 4xx. The deliver
// stage does not journal.
package journal

import (
	"slices"
	"strings"

	bongov1 "github.com/bongo-project/bongo/proto/bongo/v1"
)

// Directions named in a report.
const (
	DirectionInbound  = "inbound"
	DirectionOutbound = "outbound"
	DirectionInternal = "internal"
)

// Identity is the authenticated sender: the account id and the domain of its
// primary address. It is never taken from the envelope sender or a header,
// which anyone can forge. The zero value means no authenticated sender.
type Identity struct {
	UserID string
	Domain string
}

// Rcpt is one envelope recipient with the account it resolved to. UserID and
// Domain are empty for an external recipient.
type Rcpt struct {
	Address string
	UserID  string
	Domain  string
	// GroupDomains are the domains of the groups the recipient is reached
	// through, empty for one the sender addressed.
	GroupDomains []string
}

// Report is one journal report to write: the domain it belongs to, its
// setting and the envelope recipients it lists.
type Report struct {
	Domain     string
	Setting    *bongov1.JournalSetting
	Recipients []string
	Direction  string
}

// Plan decides which reports a message needs. settings returns a domain's
// setting, or nil when it has none.
//
// For every domain D with an enabled setting that the message touches:
//   - when the authenticated sender is a user of D, the report lists every
//     envelope recipient, Bcc included;
//   - otherwise it lists only the recipients that are users of D, so one
//     tenant's recipients never reach another tenant's journal.
//
// The journal account is never a listed recipient and a message it sends is
// not journaled; an external journal address is dropped from the list. Nothing
// is skipped on the envelope sender: it is forgeable and would let anyone
// avoid journaling.
func Plan(sender Identity, rcpts []Rcpt, settings func(domain string) (*bongov1.JournalSetting, error)) ([]Report, error) {
	candidates := map[string]bool{}
	if sender.UserID != "" && sender.Domain != "" {
		candidates[sender.Domain] = true
	}
	for _, r := range rcpts {
		if r.UserID != "" && r.Domain != "" {
			candidates[r.Domain] = true
		}
	}
	domains := make([]string, 0, len(candidates))
	for d := range candidates {
		domains = append(domains, d)
	}
	slices.Sort(domains)

	var out []Report
	for _, d := range domains {
		set, err := settings(d)
		if err != nil {
			return nil, err
		}
		if set == nil || !set.Enabled || set.Address == "" {
			continue
		}
		if set.UserId != "" && sender.UserID == set.UserId {
			continue
		}
		senderInside := sender.UserID != "" && sender.Domain == d

		var listed []string
		seen := map[string]bool{}
		allInside, hidden := true, false
		for _, r := range rcpts {
			if set.UserId != "" && r.UserID == set.UserId {
				continue
			}
			if strings.EqualFold(r.Address, set.Address) {
				continue
			}
			inside := r.UserID != "" && r.Domain == d
			if !inside {
				allInside = false
				if !senderInside {
					continue
				}
				// The members of another domain's group are that domain's
				// business. The report names the group.
				if len(r.GroupDomains) > 0 && !slices.Contains(r.GroupDomains, d) {
					hidden = true
					continue
				}
			}
			key := strings.ToLower(r.Address)
			if seen[key] {
				continue
			}
			seen[key] = true
			listed = append(listed, r.Address)
		}
		if len(listed) == 0 && !hidden {
			continue
		}
		dir := DirectionInbound
		if senderInside {
			dir = DirectionOutbound
			if allInside {
				dir = DirectionInternal
			}
		}
		out = append(out, Report{Domain: d, Setting: set, Recipients: listed, Direction: dir})
	}
	return out, nil
}
