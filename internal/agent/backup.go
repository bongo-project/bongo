package agent

import (
	"github.com/bongo-project/bongo/internal/backup"
	"github.com/bongo-project/bongo/internal/config"
	"github.com/bongo-project/bongo/internal/store"
)

// backupForbiddenDirs lists the directories a backup may not be written into
// or below: the configured and effective data directories, the Raft data
// directory and Pebble's separate WAL directory when one is set. Empty
// entries are ignored by the backup package.
func backupForbiddenDirs(cfg *config.Config, dataDir string) []string {
	return []string{cfg.Storage.DataDir, dataDir, cfg.Cluster.Raft.DataDir, cfg.Storage.Pebble.WALDir}
}

// newRestorer builds the per-user restore service on the backup runner, so a
// restore and a backup never overlap on this node. It writes only through
// the existing mailbox, tag and blob stores (every write goes through Raft)
// and runs on the leader only.
func (a *Agent) newRestorer(runner *backup.Runner) *backup.Restorer {
	return &backup.Restorer{
		Runner:    runner,
		Mailboxes: a.Mailboxes,
		Blobs:     a.Blobs,
		Tags:      store.NewTagStore(a.Store, a),
		Quota:     a.DomainQuota,
		Namespaces: store.IMAPNamespaces{
			OtherUsers: a.Config.IMAP.OtherUsersPrefix,
			Shared:     a.Config.IMAP.SharedPrefix,
		},
		Resolve:  func(who string) (string, string, error) { return backup.Resolve(a.Store, who) },
		IsLeader: a.IsLeader,
		// Not the SMTP limit alone: IMAP APPEND and the mbox import accept
		// more, and an operator may have lowered it since the backup.
		MaxBlobBytes: max(a.Config.SMTP.Limits.MaxMessageSizeBytes(), backup.MaxValueLen),
	}
}
