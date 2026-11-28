package agent

import "github.com/bongo-project/bongo/internal/store"

// disclaimerPlanner returns the lookup web compose and SMTP submission share
// to find the sender domain's disclaimer, or nil on a node with no local
// storage (edge and agent roles), where nothing is added.
func (a *Agent) disclaimerPlanner() *store.DisclaimerPlanner {
	if a.Disclaimers == nil || a.Store == nil {
		return nil
	}
	return &store.DisclaimerPlanner{Policies: a.Disclaimers, Pebble: a.Store}
}
