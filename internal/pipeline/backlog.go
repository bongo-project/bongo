package pipeline

import (
	"log/slog"
	"sync/atomic"
)

// BacklogLimit reports when more accepted mail waits in incoming/ than max.
// SMTP checks it at MAIL and answers 451 while it is full, so a delivery
// slower than acceptance defers senders instead of filling the disk.
type BacklogLimit struct {
	spool  *SpoolStore
	max    int64
	logger *slog.Logger
	full   atomic.Bool
}

// NewBacklogLimit returns a limit of max waiting messages; max <= 0 never
// refuses.
func NewBacklogLimit(spool *SpoolStore, max int, logger *slog.Logger) *BacklogLimit {
	return &BacklogLimit{spool: spool, max: int64(max), logger: logger}
}

// Full reports whether the backlog is at or over the limit. It logs once when
// the backlog reaches the limit and once when it falls below it again.
func (l *BacklogLimit) Full() bool {
	if l == nil || l.spool == nil || l.max <= 0 {
		return false
	}
	depth := l.spool.IncomingDepth()
	full := depth >= l.max
	if l.full.Swap(full) != full {
		if full {
			l.logger.Warn("pipeline: delivery backlog full, deferring new mail", "waiting", depth, "max_incoming", l.max)
		} else {
			l.logger.Info("pipeline: delivery backlog below limit, accepting mail", "waiting", depth, "max_incoming", l.max)
		}
	}
	return full
}
