// Package diskspace watches free space and free inodes on the data directory
// and tells the write paths to refuse new work while either is nearly
// exhausted.
//
// Only paths that add data are gated: SMTP MAIL, IMAP APPEND, web compose and
// import, and CalDAV/CardDAV PUT. Raft apply, the queue worker, blob GC, the
// inbound deliver stage and every read are never gated: they free space, or
// refusing them would make replicas diverge or lose mail already acknowledged.
package diskspace

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bongo-project/bongo/internal/observability"
)

// ErrInodesUnsupported is returned by FreeInodes for a filesystem that has no
// fixed inode table to exhaust (statfs reports zero inodes, as btrfs does) or a
// platform that cannot ask. The monitor treats it like any statfs error and
// fails open.
var ErrInodesUnsupported = errors.New("free-inode sampling is not supported here")

// DefaultInterval is how often free space is sampled.
const DefaultInterval = 10 * time.Second

// Monitor samples free space and caches the verdict. A nil *Monitor is valid
// and never low.
type Monitor struct {
	dirs     []string
	minFree  uint64
	interval time.Duration
	freeFn   func(dir string) (uint64, error)
	logger   *slog.Logger

	// minInodes is the free-inode floor; 0 disables the inode check.
	minInodes uint64
	inodeFn   func(dir string) (uint64, error)

	// low is the verdict write paths read: bytes low or inodes low.
	low       atomic.Bool
	lowInodes atomic.Bool
	lowBytes  atomic.Bool

	// mu guards the transition state used only to log once per change.
	mu             sync.Mutex
	errActive      bool
	inodeErrActive bool
}

// New returns a monitor for dirs that reports low when the smallest free figure
// is below minFreeBytes. Callers do not create one when the check is disabled.
func New(dirs []string, minFreeBytes uint64, logger *slog.Logger) *Monitor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Monitor{
		dirs:     dirs,
		minFree:  minFreeBytes,
		interval: DefaultInterval,
		freeFn:   FreeBytes,
		inodeFn:  FreeInodes,
		logger:   logger,
	}
}

// SetMinFreeInodes sets the free-inode floor below which the monitor reports
// low; 0 disables the inode check. Call it before Run.
func (m *Monitor) SetMinFreeInodes(n uint64) {
	m.minInodes = n
}

// LowInodes reports whether the node is low on inodes specifically, so the
// admin page can say which resource ran short. Low is true whenever this is.
// Safe on a nil receiver.
func (m *Monitor) LowInodes() bool {
	return m != nil && m.lowInodes.Load()
}

// LowBytes reports whether free space specifically is below its threshold.
// Safe on a nil receiver.
func (m *Monitor) LowBytes() bool {
	return m != nil && m.lowBytes.Load()
}

// Low reports whether new work should be refused. It is lock-free and safe on
// a nil receiver.
func (m *Monitor) Low() bool {
	return m != nil && m.low.Load()
}

// Run samples immediately, so a node that starts with a full disk refuses at
// once, then on every interval until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	m.sample()
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.sample()
		}
	}
}

// sample takes the smallest free figure across the directories. A statfs error
// fails open: that directory is skipped, and a failing statfs never stops mail.
func (m *Monitor) sample() {
	var (
		minFreeSeen uint64
		minDir      string
		have        bool
		sawErr      bool
	)
	for _, dir := range m.dirs {
		free, err := m.freeFn(dir)
		if err != nil {
			sawErr = true
			m.mu.Lock()
			first := !m.errActive
			m.errActive = true
			m.mu.Unlock()
			if first {
				m.logger.Warn("storage free-space check failed, not refusing work", "dir", dir, "error", err)
			}
			continue
		}
		if !have || free < minFreeSeen {
			minFreeSeen, minDir, have = free, dir, true
		}
	}
	if !sawErr {
		m.mu.Lock()
		m.errActive = false
		m.mu.Unlock()
	}

	lowBytes := have && minFreeSeen < m.minFree
	lowInodes, minInodesSeen, inodeDir := m.sampleInodes()
	nowLow := lowBytes || lowInodes
	wasInodes := m.lowInodes.Swap(lowInodes)
	wasBytes := m.lowBytes.Swap(lowBytes)
	was := m.low.Swap(nowLow)
	if nowLow {
		observability.StorageLow.Set(1)
	} else {
		observability.StorageLow.Set(0)
	}
	bytesAttrs := func() []any {
		return []any{"dir", minDir, "free_mb", minFreeSeen >> 20, "threshold_mb", m.minFree >> 20}
	}
	inodeAttrs := func() []any {
		return []any{"dir_inodes", inodeDir, "free_inodes", minInodesSeen, "threshold_inodes", m.minInodes}
	}
	switch {
	case nowLow && !was:
		attrs := []any{"dir", minDir}
		if lowBytes {
			attrs = bytesAttrs()
		}
		if lowInodes {
			attrs = append(attrs, inodeAttrs()...)
		}
		m.logger.Warn("storage low", attrs...)
	case nowLow:
		// Already low: log each condition that changed on its own, so a node
		// low on space that then runs out of inodes too (or the reverse) says
		// so, and says when one of the two clears while the other holds.
		if lowBytes && !wasBytes {
			m.logger.Warn("storage low: free space below threshold too", bytesAttrs()...)
		}
		if lowInodes && !wasInodes {
			m.logger.Warn("storage low: free inodes below threshold too", inodeAttrs()...)
		}
		if !lowBytes && wasBytes {
			m.logger.Info("storage free space no longer below threshold, still low on inodes")
		}
		if !lowInodes && wasInodes {
			m.logger.Info("storage free inodes no longer below threshold, still low on space")
		}
	case was && have:
		m.logger.Info("storage recovered")
	case was:
		m.logger.Warn("storage free-space check failed while low, no longer refusing work")
	}
}

// SetFreeFunc replaces the statfs call. It exists so tests in other packages
// can inject free-space figures; call it before Run.
func (m *Monitor) SetFreeFunc(fn func(dir string) (uint64, error)) {
	m.freeFn = fn
}

// sampleInodes takes the smallest free-inode figure across the directories.
// An error or an unsupported filesystem skips that directory (fail open), as
// for bytes; the first failure is logged once until a clean sample.
func (m *Monitor) sampleInodes() (low bool, minSeen uint64, minDir string) {
	if m.minInodes == 0 || m.inodeFn == nil {
		return false, 0, ""
	}
	have, sawErr := false, false
	for _, dir := range m.dirs {
		free, err := m.inodeFn(dir)
		if err != nil {
			sawErr = true
			if !errors.Is(err, ErrInodesUnsupported) {
				m.mu.Lock()
				first := !m.inodeErrActive
				m.inodeErrActive = true
				m.mu.Unlock()
				if first {
					m.logger.Warn("storage free-inode check failed, not refusing work", "dir", dir, "error", err)
				}
			}
			continue
		}
		if !have || free < minSeen {
			minSeen, minDir, have = free, dir, true
		}
	}
	if !sawErr {
		m.mu.Lock()
		m.inodeErrActive = false
		m.mu.Unlock()
	}
	return have && minSeen < m.minInodes, minSeen, minDir
}

// SetFreeInodesFunc replaces the inode statfs call, for tests.
func (m *Monitor) SetFreeInodesFunc(fn func(dir string) (uint64, error)) {
	m.inodeFn = fn
}
