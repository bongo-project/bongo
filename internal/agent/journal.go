package agent

import (
	"github.com/bongo-project/bongo/internal/journal"
	"github.com/bongo-project/bongo/internal/store"
)

// buildJournaler creates the journaler the SMTP backend, web compose and the
// fetch worker share. It needs the stores, the blob store and the Raft
// applier, so nodes that have none (edge, agent) never journal: their
// protocol listeners do not accept mail.
func (a *Agent) buildJournaler(resolver *store.RecipientResolver) {
	if a.JournalStore == nil || a.Store == nil || a.Blobs == nil || a.Raft == nil || resolver == nil {
		return
	}
	deps := journal.Deps{
		Settings: a.JournalStore.Get,
		Resolver: resolver,
		UserDomain: func(userID string) (string, bool, error) {
			return store.UserPrimaryDomain(a.Store, userID)
		},
		AliasOf: func(domain string) (string, bool, error) {
			return store.DomainAliasOf(a.Store, domain)
		},
		Blobs:   a.Blobs,
		Applier: a,
		Pebble:  a.Store,
		Logger:  a.logger,
	}
	if a.QueueStore != nil {
		deps.Queue = a.QueueStore
	}
	a.Journaler = journal.New(deps)
}

// fetchJournaler returns the journaler for the fetch worker, or nil.
func (a *Agent) fetchJournaler() fetchJournaler {
	if a.Journaler == nil {
		return nil
	}
	return a.Journaler
}
