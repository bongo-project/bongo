package agent

import "github.com/bongo-project/bongo/internal/config"

// backupForbiddenDirs lists the directories a backup may not be written into
// or below: the configured and effective data directories, the Raft data
// directory and Pebble's separate WAL directory when one is set. Empty
// entries are ignored by the backup package.
func backupForbiddenDirs(cfg *config.Config, dataDir string) []string {
	return []string{cfg.Storage.DataDir, dataDir, cfg.Cluster.Raft.DataDir, cfg.Storage.Pebble.WALDir}
}
